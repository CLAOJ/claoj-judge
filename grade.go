package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
)

// terminal packets end a submission on tiervnoj's side.
var terminal = map[string]bool{
	"grading-end":           true,
	"compile-error":         true,
	"internal-error":        true,
	"submission-terminated": true,
}

// Agent grades one asynq task at a time on the local tiervnoj child.
type Agent struct {
	child     *Child
	post      func(Packet) error
	stopping  atomic.Bool   // set on SIGTERM: asynq re-queues the task, so don't abort it
	busy      atomic.Bool   // a task is in hand (the Puller waits for idle to switch queues)
	abortWait time.Duration // how long to wait for tiervnoj to confirm an abort
	// lastErr returns the task's last recorded failure ("" if unknown).
	lastErr func(queue, taskID string) string
	// enrollKey verifies tasks queued before this judge had a row ("" if unused).
	enrollKey string
	problems  *ProblemCache // nil: every problem is mounted
}

// ProcessTask implements asynq.Handler.
func (a *Agent) ProcessTask(ctx context.Context, t *asynq.Task) error {
	a.busy.Store(true)
	defer a.busy.Store(false)
	// The backend signs each task once per judge key (claoj/jobs
	// signJudgeTask); a task without a signature under our key is not a
	// grading job.
	var env struct {
		Packet json.RawMessage `json:"packet"`
		Sigs   []string        `json:"sigs"`
	}
	if err := json.Unmarshal(t.Payload(), &env); err != nil {
		return fmt.Errorf("bad judge task payload: %v: %w", err, asynq.SkipRetry)
	}
	signed := false
	for _, key := range []string{a.child.key, a.enrollKey} {
		if key == "" {
			continue
		}
		m := hmac.New(sha256.New, []byte(key))
		m.Write(env.Packet)
		want := m.Sum(nil)
		for _, s := range env.Sigs {
			if sig, err := hex.DecodeString(s); err == nil && hmac.Equal(sig, want) {
				signed = true
			}
		}
	}
	if !signed {
		return fmt.Errorf("judge task signature invalid: %w", asynq.SkipRetry)
	}
	var req Packet
	if err := json.Unmarshal(env.Packet, &req); err != nil {
		return fmt.Errorf("bad judge task payload: %v: %w", err, asynq.SkipRetry)
	}
	retried, _ := asynq.GetRetryCount(ctx)
	maxRetry, _ := asynq.GetMaxRetry(ctx)
	queue, _ := asynq.GetQueueName(ctx)
	taskID, _ := asynq.GetTaskID(ctx)
	if a.aborted(retried, queue, taskID) {
		// The backend already marked the submission AB; don't regrade it.
		log.Printf("task %s was aborted; not regrading", taskID)
		return fmt.Errorf("submission aborted: %w", asynq.SkipRetry)
	}
	// A failed attempt is not necessarily a crash: asynq counts every handler
	// error and lease expiry, so SIGTERM mid-grade, an errNoChild reconnect
	// gap and a >5min backend outage all land here too. On the last attempt
	// the retry budget is exhausted - report IE instead of retrying forever.
	giveUp := retried > 0 && retried >= maxRetry
	if a.problems != nil && !giveUp {
		code, _ := req["problem-id"].(string)
		if err := a.problems.Ensure(ctx, code); err != nil {
			return err
		}
	}
	return a.grade(ctx, req, giveUp)
}

// aborted reports whether this attempt is asynq's retry of a task the backend
// aborted. asynq counts Inspector.CancelProcessing as a failure and retries
// the task (recording "context canceled"), whatever the handler returns; a
// shutdown requeues instead and a timeout records "deadline exceeded", so a
// cancel is the only source of that error. Without this check an aborted
// submission was regraded and, aborted again, ended as IE.
func (a *Agent) aborted(retried int, queue, taskID string) bool {
	return retried > 0 && a.lastErr != nil && a.lastErr(queue, taskID) == context.Canceled.Error()
}

func (a *Agent) grade(ctx context.Context, req Packet, giveUp bool) error {
	id := req.SubmissionID()
	if giveUp {
		return a.post(Packet{"name": "internal-error", "submission-id": id, "message": "judge task failed after exhausting its retries"})
	}
	if err := a.child.Send(req); err != nil {
		return err
	}

	done := ctx.Done()
	var abortTimeout <-chan time.Time
	for {
		select {
		case p := <-a.child.Events():
			if p.SubmissionID() != id {
				continue // late packet from an earlier submission
			}
			if err := a.post(p); err != nil {
				return err
			}
			if terminal[p.Name()] {
				return nil
			}
		case <-done:
			if a.stopping.Load() {
				return ctx.Err() // shutting down: asynq re-queues for another judge
			}
			done = nil // aborted via CancelProcessing (or task timeout)
			if err := a.child.Send(Packet{"name": "terminate-submission"}); err != nil {
				return a.post(Packet{"name": "submission-terminated", "submission-id": id})
			}
			abortTimeout = time.After(a.abortWait)
		case <-abortTimeout:
			// tiervnoj never confirmed; record the abort ourselves
			return a.post(Packet{"name": "submission-terminated", "submission-id": id})
		}
	}
}
