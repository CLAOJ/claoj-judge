package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// enrolledKey is the auth key of a judge that registers itself. The backend
// computes the same (claoj/jobs EnrolledJudgeKey).
func enrolledKey(enrollKey, name string) string {
	m := hmac.New(sha256.New, []byte(enrollKey))
	m.Write([]byte(name))
	return hex.EncodeToString(m.Sum(nil))
}

// register creates this judge's row on the backend, or confirms it. It waits
// for a backend that is not up yet.
func register(c *http.Client, url, name, key string, maxWait, backoff time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		req, err := http.NewRequest(http.MethodPost, url, nil)
		if err != nil {
			return err
		}
		req.SetBasicAuth(name, key)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
			switch s := resp.StatusCode; {
			case s < 300:
				return nil
			case s == http.StatusConflict:
				return fmt.Errorf("the name %q belongs to a judge with another key; pick another JUDGE_NAME or delete that judge on the admin page", name)
			case s == http.StatusNotFound:
				return fmt.Errorf("the backend has no JUDGE_ENROLL_KEY")
			case s < 500:
				return fmt.Errorf("the backend refused judge %q: status %d (is JUDGE_ENROLL_KEY the same?)", name, s)
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().Add(backoff).After(deadline) {
			return err
		}
		log.Printf("register: %v; retrying", err)
		time.Sleep(backoff)
	}
}

// withoutSecrets drops the keys from an environment. The engine passes its own
// to most compilers, and some languages can read it while compiling.
func withoutSecrets(env []string) []string {
	var out []string
	for _, kv := range env {
		switch name, _, _ := strings.Cut(kv, "="); name {
		case "JUDGE_KEY", "JUDGE_ENROLL_KEY", "REDIS_PASSWORD":
		default:
			out = append(out, kv)
		}
	}
	return out
}

// expandName replaces {n} in a JUDGE_NAME by the lowest number no other judge
// on this host holds, so `--scale` gives every replica its own name and the
// same names come back after a recreate. The lock in dir, which the replicas
// must share, is held until this process ends.
func expandName(name, dir string) (string, error) {
	if !strings.Contains(name, "{n}") {
		return name, nil
	}
	for n := 1; ; n++ {
		_, err := lockFile(dir, fmt.Sprintf("replica %d", n), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return strings.ReplaceAll(name, "{n}", strconv.Itoa(n)), nil
		}
		if err != syscall.EWOULDBLOCK {
			return "", fmt.Errorf("JUDGE_NAME has {n}, which needs a writable %s shared by the replicas: %w", dir, err)
		}
	}
}
