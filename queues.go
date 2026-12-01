package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/hibiken/asynq"
)

// fetchQueues asks the backend which asynq queues this judge reads, highest
// priority first (GET /internal/judge/queues). Admins change it from the judge
// form: normal work and/or dedicated contests.
func fetchQueues(c *http.Client, url, name, key string) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(name, key)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, errUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("queues: status %d", resp.StatusCode)
	}
	var body struct {
		Queues []string `json:"queues"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Queues, nil
}

// queuePriorities turns an ordered queue list into asynq strict priorities:
// the first queue is always drained before the next.
func queuePriorities(queues []string) map[string]int {
	m := make(map[string]int, len(queues))
	for i, q := range queues {
		m[q] = len(queues) - i
	}
	return m
}

// Puller runs one asynq server over the current queue list and swaps it when
// the list changes. The swap waits until the agent is idle, so a reassignment
// never interrupts a grading.
type Puller struct {
	Agent *Agent
	Redis asynq.RedisClientOpt
	Fetch func() ([]string, error)
	Every time.Duration

	cur []string
	srv *asynq.Server
}

func (p *Puller) start(queues []string) {
	p.cur = queues
	p.srv = nil
	if len(queues) == 0 {
		log.Printf("queues: none assigned; idle")
		return
	}
	srv := asynq.NewServer(p.Redis, asynq.Config{
		Concurrency:     1, // one tiervnoj grades one submission at a time; scale with replicas
		Queues:          queuePriorities(queues),
		StrictPriority:  true,
		ShutdownTimeout: 25 * time.Second, // keep the container stop grace period above this
		RetryDelayFunc:  func(int, error, *asynq.Task) time.Duration { return time.Second },
	})
	if err := srv.Start(p.Agent); err != nil {
		log.Fatalf("asynq: %v", err)
	}
	p.srv = srv
	log.Printf("queues: reading %v", queues)
}

// Run pulls until stop is closed, re-reading the queue list every p.Every.
// A backend that can't be reached keeps the current queues ("judge" at start).
func (p *Puller) Run(stop <-chan struct{}) {
	queues, err := p.Fetch()
	if err != nil {
		log.Printf("queues: %v; starting on the shared queue", err)
		queues = []string{"judge"}
	}
	p.start(queues)
	tick := time.NewTicker(p.Every)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			p.Agent.stopping.Store(true)
			if p.srv != nil {
				p.srv.Shutdown()
			}
			return
		case <-tick.C:
			next, err := p.Fetch()
			if err != nil {
				log.Printf("queues: %v", err)
				continue
			}
			if slices.Equal(next, p.cur) {
				continue
			}
			if p.srv != nil {
				p.srv.Stop() // no new tasks; the one in hand finishes
				for p.Agent.busy.Load() {
					time.Sleep(time.Second)
				}
				// A task dequeued just before Stop is cancelled by Shutdown;
				// stopping makes that a re-queue, not an abort.
				p.Agent.stopping.Store(true)
				p.srv.Shutdown()
				p.Agent.stopping.Store(false)
			}
			p.start(next)
		}
	}
}
