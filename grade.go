package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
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
	post      func(context.Context, Packet) error
	mu        sync.Mutex    // held while grading: asynq hands out the next task before a cancelled one has wound down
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
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err() // lost while waiting for the previous task
	}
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
	lastErr := ""
	if retried > 0 {
		lastErr = a.taskErr(queue, taskID)
	}
	if lastErr == context.Canceled.Error() {
		// The backend already marked the submission AB; don't regrade it.
		log.Printf("task %s was aborted; not regrading", taskID)
		return fmt.Errorf("submission aborted: %w", asynq.SkipRetry)
	}
	// Give up on a submission that keeps killing judges or times out twice. An
	// outage never gets here: countsAsFailure keeps it out of the count.
	giveUp := retried > 0 && retried >= maxRetry ||
		retried >= 2 && lastErr == context.DeadlineExceeded.Error()
	if a.problems != nil && !giveUp {
		code, _ := req["problem-id"].(string)
		if err := a.problems.Ensure(ctx, code); err != nil {
			return err
		}
	}
	return a.grade(ctx, req, giveUp, queue, taskID)
}

// countsAsFailure is asynq's IsFailure: whether an attempt uses up one of the
// task's retries. A backend that is down, or a tiervnoj that is reconnecting,
// says nothing about the submission.
func countsAsFailure(err error) bool {
	return err != nil && !errors.Is(err, errUnreachable) && !errors.Is(err, errNoChild)
}

// taskErr is the last failure asynq recorded for a task. "context canceled"
// means the backend aborted it: asynq counts Inspector.CancelProcessing as a
// failure and retries the task, whatever the handler returns. A shutdown
// re-queues without an error, a lost lease records "task lease expired" and a
// timeout "deadline exceeded", so a cancel is the only source of that error.
func (a *Agent) taskErr(queue, taskID string) string {
	if a.lastErr == nil {
		return ""
	}
	return a.lastErr(queue, taskID)
}

func (a *Agent) grade(ctx context.Context, req Packet, giveUp bool, queue, taskID string) error {
	id := req.SubmissionID()
	if giveUp {
		return a.post(ctx, Packet{"name": "internal-error", "submission-id": id, "message": "judge task failed after exhausting its retries"})
	}
	if err := a.child.Send(req); err != nil {
		return err
	}

	acked := false
	for {
		select {
		case p := <-a.child.Events():
			if p.SubmissionID() != id {
				continue // late packet from an earlier submission
			}
			// Before the acknowledgement: left over from an earlier attempt.
			if acked = acked || p.Name() == "submission-acknowledged"; !acked {
				continue
			}
			last := terminal[p.Name()]
			err := a.post(ctx, p)
			if err == nil {
				if last {
					return nil
				}
				continue
			}
			if !last {
				a.stopChild(id) // or its packets would mix into the next attempt
			}
			if ctx.Err() != nil {
				return a.interrupted(ctx, id, queue, taskID)
			}
			return err
		case <-ctx.Done():
			a.stopChild(id)
			return a.interrupted(ctx, id, queue, taskID)
		}
	}
}

// interrupted ends a grade whose task was taken away: aborted by the backend,
// re-queued on shutdown, timed out, or its lease expired because Redis was
// gone. Only an abort is a result; otherwise the task is graded again, maybe
// by another judge already, so nothing may be reported.
func (a *Agent) interrupted(ctx context.Context, id int64, queue, taskID string) error {
	if a.taskErr(queue, taskID) == context.Canceled.Error() {
		return a.post(context.WithoutCancel(ctx), Packet{"name": "submission-terminated", "submission-id": id})
	}
	return ctx.Err()
}

// stopChild makes tiervnoj drop submission id and discards what it still sends.
func (a *Agent) stopChild(id int64) {
	if err := a.child.Send(Packet{"name": "terminate-submission"}); err != nil {
		return
	}
	timeout := time.After(a.abortWait)
	for {
		select {
		case p := <-a.child.Events():
			if p.SubmissionID() == id && terminal[p.Name()] {
				return
			}
		case <-timeout:
			log.Printf("tiervnoj did not confirm stopping submission %d", id)
			return
		}
	}
}
