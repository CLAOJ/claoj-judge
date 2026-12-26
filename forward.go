package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

var (
	errUnauthorized = errors.New("backend rejected judge credentials")
	// errUnreachable: the backend is down or restarting. Not the submission's
	// fault, so it does not use up the task's retries (countsAsFailure).
	errUnreachable = errors.New("backend unreachable")
)

// unreachable reports whether no backend answered: a network error (status 0)
// or the gateway in front of remote judges saying so.
func unreachable(status int) bool {
	return status == 0 || status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// Forwarder POSTs judge packets to the backend's /internal/judge/event.
// Callers send one packet at a time and wait, which keeps per-submission
// order even when the backend Service load-balances across replicas.
type Forwarder struct {
	URL     string        // e.g. http://backend:8081/internal/judge/event
	Name    string        // judge_judge.name
	Key     string        // judge_judge.auth_key
	Client  *http.Client  //
	MaxWait time.Duration // give up after this long; the asynq task is then retried
	Backoff time.Duration // first retry delay; doubles up to 10 s

	rtt atomic.Int64 // ns of the last 2xx response; see RTT
}

// RTT is the round trip of the most recent successful Post - the agent's own
// view of how far the backend is. Zero until the first success.
func (f *Forwarder) RTT() time.Duration { return time.Duration(f.rtt.Load()) }

// Post delivers p, retrying network errors and 5xx. 401/403 return
// errUnauthorized; 400 (malformed packet) is logged and dropped. It stops when
// ctx ends: a judge that lost its task must not report on it later.
func (f *Forwarder) Post(ctx context.Context, p Packet) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(f.MaxWait)
	wait := f.Backoff
	for {
		status, err := f.postOnce(ctx, body)
		switch {
		case err == nil && status < 300:
			return nil
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return errUnauthorized
		case status == http.StatusBadRequest:
			log.Printf("forward: backend rejected %q as malformed; dropping it", p.Name())
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().Add(wait).After(deadline) {
			if unreachable(status) {
				return fmt.Errorf("forward %q: giving up: status %d, err %v: %w", p.Name(), status, err, errUnreachable)
			}
			return fmt.Errorf("forward %q: giving up: status %d, err %v", p.Name(), status, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if wait *= 2; wait > 10*time.Second {
			wait = 10 * time.Second
		}
	}
}

func (f *Forwarder) postOnce(ctx context.Context, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(f.Name, f.Key)
	start := time.Now()
	resp, err := f.Client.Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 300 {
		f.rtt.Store(int64(time.Since(start)))
	}
	return resp.StatusCode, nil
}
