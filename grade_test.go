package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorder collects posted packets.
type recorder struct {
	mu  sync.Mutex
	got []Packet
	err error
}

func (r *recorder) post(ctx context.Context, p Packet) error {
	if ctx.Err() != nil {
		return ctx.Err() // like Forwarder.Post
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, p)
	return r.err
}

func (r *recorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, p := range r.got {
		out = append(out, p.Name())
	}
	return out
}

func newAgent(t *testing.T) (*Agent, *recorder, net.Conn) {
	t.Helper()
	child, addr := startChild(t, "secret")
	judge := fakeJudge(t, addr, "secret")
	rec := &recorder{}
	return &Agent{child: child, post: rec.post, abortWait: 200 * time.Millisecond}, rec, judge
}

var request = Packet{"name": "submission-request", "submission-id": float64(7), "problem-id": "aplusb"}

var ack = Packet{"name": "submission-acknowledged", "submission-id": 7}

func lastErr(s string) func(string, string) string {
	return func(string, string) string { return s }
}

// expectPacket reads the next packet the agent sent tiervnoj.
func expectPacket(t *testing.T, judge net.Conn, name string) Packet {
	t.Helper()
	judge.SetReadDeadline(time.Now().Add(2 * time.Second))
	p, err := readPacket(judge)
	require.NoError(t, err)
	require.Equal(t, name, p.Name())
	return p
}

func TestGrade_HappyPathForwardsInOrderAndSkipsStale(t *testing.T) {
	a, rec, judge := newAgent(t)
	go func() {
		expectPacket(t, judge, "submission-request")
		for _, p := range []Packet{
			{"name": "submission-acknowledged", "submission-id": 7},
			{"name": "grading-begin", "submission-id": 7},
			{"name": "test-case-status", "submission-id": 6}, // stale: another submission
			{"name": "test-case-status", "submission-id": 7, "cases": []interface{}{}},
			{"name": "grading-end", "submission-id": 7},
		} {
			writePacket(judge, p)
		}
	}()

	require.NoError(t, a.grade(context.Background(), request, false, "judge", "sub-7"))
	assert.Equal(t, []string{"submission-acknowledged", "grading-begin", "test-case-status", "grading-end"}, rec.names())
}

func TestGrade_CompileErrorIsTerminal(t *testing.T) {
	a, rec, judge := newAgent(t)
	go func() {
		expectPacket(t, judge, "submission-request")
		writePacket(judge, ack)
		writePacket(judge, Packet{"name": "compile-error", "submission-id": 7, "log": "boom"})
	}()

	require.NoError(t, a.grade(context.Background(), request, false, "judge", "sub-7"))
	assert.Equal(t, []string{"submission-acknowledged", "compile-error"}, rec.names())
}

func TestGrade_AbortSendsTerminateAndForwardsTermination(t *testing.T) {
	a, rec, judge := newAgent(t)
	a.lastErr = lastErr("context canceled")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		expectPacket(t, judge, "submission-request")
		writePacket(judge, ack)
		writePacket(judge, Packet{"name": "grading-begin", "submission-id": 7})
		time.Sleep(50 * time.Millisecond)
		cancel() // asynq CancelProcessing
		expectPacket(t, judge, "terminate-submission")
		writePacket(judge, Packet{"name": "submission-terminated", "submission-id": 7})
	}()

	require.NoError(t, a.grade(ctx, request, false, "judge", "sub-7"))
	assert.Equal(t, []string{"submission-acknowledged", "grading-begin", "submission-terminated"}, rec.names())
}

func TestGrade_AbortWithoutAnswerRecordsTermination(t *testing.T) {
	a, rec, judge := newAgent(t)
	a.lastErr = lastErr("context canceled")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		expectPacket(t, judge, "submission-request")
		cancel()
		expectPacket(t, judge, "terminate-submission") // ...and never answer
	}()

	require.NoError(t, a.grade(ctx, request, false, "judge", "sub-7"))
	assert.Equal(t, []string{"submission-terminated"}, rec.names())
}

// A shutdown, or a lease lost while Redis was down, takes the task away without
// an abort: it is graded again, so no result may be reported.
func TestGrade_LostTaskReportsNothing(t *testing.T) {
	for _, last := range []string{"", "asynq: task lease expired"} {
		a, rec, judge := newAgent(t)
		a.lastErr = lastErr(last)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			expectPacket(t, judge, "submission-request")
			cancel()
			expectPacket(t, judge, "terminate-submission")
			writePacket(judge, Packet{"name": "submission-terminated", "submission-id": 7})
		}()

		assert.ErrorIs(t, a.grade(ctx, request, false, "judge", "sub-7"), context.Canceled)
		assert.Empty(t, rec.names())
	}
}

// After a backend outage the retry must see only its own packets: leftovers of
// the first attempt would end it early, with tests missing.
func TestGrade_RetryIgnoresPacketsOfTheFailedAttempt(t *testing.T) {
	a, rec, judge := newAgent(t)
	rec.err = errUnreachable
	go func() {
		expectPacket(t, judge, "submission-request")
		writePacket(judge, ack)
		expectPacket(t, judge, "terminate-submission")
		for _, n := range []string{"grading-begin", "grading-end", "submission-terminated"} {
			writePacket(judge, Packet{"name": n, "submission-id": 7})
		}
		expectPacket(t, judge, "submission-request")
		for _, n := range []string{"submission-acknowledged", "grading-begin", "grading-end"} {
			writePacket(judge, Packet{"name": n, "submission-id": 7})
		}
	}()
	require.ErrorIs(t, a.grade(context.Background(), request, false, "judge", "sub-7"), errUnreachable)
	time.Sleep(100 * time.Millisecond) // the late submission-terminated is queued by now
	rec.err, rec.got = nil, nil
	require.NoError(t, a.grade(context.Background(), request, false, "judge", "sub-7"))
	assert.Equal(t, []string{"submission-acknowledged", "grading-begin", "grading-end"}, rec.names())
}

func TestCountsAsFailure(t *testing.T) {
	assert.False(t, countsAsFailure(errNoChild))
	assert.False(t, countsAsFailure(fmt.Errorf("problem x: %w", errUnreachable)))
	assert.True(t, countsAsFailure(errors.New("asynq: task lease expired")))
}

func TestGrade_GiveUpReportsInternalErrorWithoutGrading(t *testing.T) {
	a, rec, judge := newAgent(t)

	require.NoError(t, a.grade(context.Background(), request, true, "judge", "sub-7"))
	assert.Equal(t, []string{"internal-error"}, rec.names())
	assert.Equal(t, int64(7), rec.got[0].SubmissionID())

	judge.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, err := readPacket(judge)
	assert.Error(t, err) // tiervnoj never saw the submission
}

func TestGrade_PostErrorFailsTheTask(t *testing.T) {
	a, rec, judge := newAgent(t)
	rec.err = errors.New("backend down")
	go func() {
		expectPacket(t, judge, "submission-request")
		writePacket(judge, ack)
		writePacket(judge, Packet{"name": "grading-begin", "submission-id": 7})
	}()

	assert.Error(t, a.grade(context.Background(), request, false, "judge", "sub-7"))
}

func TestGrade_NoChildFailsTheTask(t *testing.T) {
	a := &Agent{child: NewChild("secret"), post: (&recorder{}).post}
	assert.ErrorIs(t, a.grade(context.Background(), request, false, "judge", "sub-7"), errNoChild)
}
