// Command claoj-judge pulls submissions from the asynq queues the backend
// assigns it (the shared "judge" queue and/or contest queues),
// grades them on a local tiervnoj (DMOJ) process and POSTs every judge
// packet to the backend's /internal/judge/event.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
)

func main() {
	redisAddr := mustEnv("REDIS_ADDR")
	backendURL := mustEnv("BACKEND_URL")
	name, err := expandName(mustEnv("JUDGE_NAME"), "/problems")
	if err != nil {
		log.Fatal(err)
	}
	internal := strings.TrimRight(backendURL, "/") + "/internal/judge/"
	client := &http.Client{Timeout: 30 * time.Second}
	enrollKey := os.Getenv("JUDGE_ENROLL_KEY")
	var key string
	if enrollKey != "" {
		key = enrolledKey(enrollKey, name)
		if err := register(client, internal+"register", name, key, 5*time.Minute, 3*time.Second); err != nil {
			log.Fatalf("register: %v", err)
		}
	} else {
		key = mustEnv("JUDGE_KEY")
	}
	redisDB, err := strconv.Atoi(env("REDIS_DB", "0"))
	if err != nil {
		log.Fatalf("REDIS_DB: %v", err)
	}
	port := env("CHILD_PORT", "9999")

	// 1. Loopback bridge for tiervnoj. The forwarder is wired in before
	// tiervnoj spawns: every authenticated handshake reports the executor
	// list as a "judge-runtimes" event, synchronously ahead of Ready(), so
	// the first report always beats the queue's first task - and every
	// reconnect reports it again, which is what keeps the backend's
	// delete-then-insert honest after a reconnect.
	fwd := &Forwarder{
		URL:     internal + "event",
		Name:    name,
		Key:     key,
		Client:  client,
		MaxWait: 5 * time.Minute,
		Backoff: 500 * time.Millisecond,
	}
	child := NewChild(key)
	child.onRuntimes = func(p Packet) {
		if err := fwd.Post(context.Background(), p); err != nil {
			log.Printf("judge-runtimes: %v", err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	go child.Serve(ln)
	go child.KeepAlive(60 * time.Second)

	// 2. Spawn tiervnoj; if it dies, die with it so the orchestrator restarts us.
	cmd := exec.Command(env("TIERVNOJ_ENTRY", "/judge/.docker/entry"), "run",
		"-p", port, "-c", env("JUDGE_YML", "/judge/judge.yml"), "--no-watchdog",
		// The scan at start finds no problem root while a cached /problems is
		// still empty, and the agent has no use for the list of problems.
		"--skip-first-scan",
		// OBJC: the image has gcc but no gnustep, so it can only fail its
		// self-test; no language uses it.
		"--exclude-executors", env("EXCLUDE_EXECUTORS", "OBJC"),
		"127.0.0.1", name, key)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = withoutSecrets(os.Environ())
	if err := cmd.Start(); err != nil {
		log.Fatalf("start tiervnoj: %v", err)
	}
	go func() { log.Fatalf("tiervnoj exited: %v", cmd.Wait()) }()

	// tiervnoj self-tests every executor before connecting; that takes a while.
	for deadline := time.Now().Add(15 * time.Minute); !child.Ready(); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			log.Fatal("tiervnoj did not connect within 15 minutes")
		}
	}
	log.Printf("judge %q ready", name)

	// 3. Report the backend round trip on a timer so judge_judge.ping stays
	// fresh while the queue is idle; grading packets refresh it too.
	go reportStatus(fwd)

	// 4. Pull work.
	redisOpt := asynq.RedisClientOpt{Addr: redisAddr, Username: os.Getenv("REDIS_USERNAME"), Password: os.Getenv("REDIS_PASSWORD"), DB: redisDB}
	inspector := asynq.NewInspector(redisOpt)
	agent := &Agent{child: child, abortWait: 30 * time.Second, enrollKey: enrollKey}
	if gb := os.Getenv("PROBLEM_CACHE_GB"); gb != "" {
		n, err := strconv.ParseFloat(gb, 64)
		if err != nil || n <= 0 {
			log.Fatalf("PROBLEM_CACHE_GB: %q is not a size", gb)
		}
		agent.problems = &ProblemCache{
			Dir: "/problems", MaxBytes: int64(n * 1e9), URL: internal + "problem/", Name: name, Key: key,
			// No overall timeout: a problem can be hundreds of MB. The task's context ends it.
			Client:  &http.Client{},
			MaxWait: 5 * time.Minute, Backoff: 3 * time.Second,
		}
	}
	agent.lastErr = func(queue, id string) string {
		info, err := inspector.GetTaskInfo(queue, id)
		if err != nil {
			log.Printf("task info %s: %v", id, err)
			return ""
		}
		return info.LastErr
	}
	agent.post = func(ctx context.Context, p Packet) error {
		err := fwd.Post(ctx, p)
		if errors.Is(err, errUnauthorized) {
			log.Fatalf("backend rejected judge %q: JUDGE_NAME/JUDGE_KEY must match a judge_judge row", name)
		}
		return err
	}

	puller := &Puller{
		Agent: agent,
		Redis: redisOpt,
		Fetch: func() ([]string, error) { return fetchQueues(client, internal+"queues", name, key) },
		Every: 30 * time.Second,
	}
	stop := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
		<-sig
		close(stop)
	}()
	puller.Run(stop)
	os.Exit(0)
}

// reportStatus POSTs the agent's last measured backend round trip plus the
// machine load every 30 s. The round trip is from the previous successful Post
// (this one refreshes it); the agent also reports on every connect, so ping is
// populated before the first tick and stays fresh. Nothing is sent until a
// round trip has been measured.
func reportStatus(f *Forwarder) {
	for range time.Tick(30 * time.Second) {
		rtt := f.RTT()
		if rtt <= 0 {
			continue
		}
		pkt := Packet{"name": "judge-status", "ping": float64(rtt.Milliseconds())}
		if load, ok := hostLoad(); ok {
			pkt["load"] = load
		}
		if err := f.Post(context.Background(), pkt); err != nil {
			log.Printf("judge-status: %v", err)
		}
	}
}

// hostLoad is v1's judge_judge.load: the 1-minute load average divided by the
// processor count ("to be fair", per v1's field help). v1's judge daemon sent
// the same from the judge host; the container reads /proc/loadavg, which is
// the host's, so the value stays comparable.
func hostLoad() (float64, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	return parseLoadAvg(string(b), runtime.NumCPU())
}

// parseLoadAvg reads the 1-minute field of a /proc/loadavg line and normalises
// it by ncpu. Split out so it is testable off Linux.
func parseLoadAvg(s string, ncpu int) (float64, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, false
	}
	avg, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || avg < 0 {
		return 0, false
	}
	if ncpu < 1 {
		ncpu = 1
	}
	return avg / float64(ncpu), true
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("%s is required", k)
	}
	return v
}
