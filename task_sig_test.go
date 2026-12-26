package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envelope(t *testing.T, key string, p Packet, tamper bool) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	m := hmac.New(sha256.New, []byte(key))
	m.Write(raw)
	if tamper {
		raw, _ = json.Marshal(Packet{"name": "submission-request", "submission-id": float64(8), "problem-id": "aplusb"})
	}
	// Another agent's signature rides along; only ours has to match.
	other := hmac.New(sha256.New, []byte("other-agent"))
	other.Write(raw)
	out, err := json.Marshal(map[string]any{"packet": json.RawMessage(raw), "sigs": []string{hex.EncodeToString(other.Sum(nil)), hex.EncodeToString(m.Sum(nil))}})
	require.NoError(t, err)
	return out
}

// Only tasks the backend signed with the shared judge key are graded; a queue
// writer without it can't pick the submission id or the source
// (audit finding grade.go:task-payload-selects-submission-id).
func TestProcessTask_RequiresBackendSignature(t *testing.T) {
	a, rec, judge := newAgent(t) // child key "secret"
	ctx := context.Background()

	for name, payload := range map[string][]byte{
		"unsigned":  func() []byte { b, _ := json.Marshal(request); return b }(),
		"wrong key": envelope(t, "other", request, false),
		"tampered":  envelope(t, "secret", request, true),
	} {
		err := a.ProcessTask(ctx, asynq.NewTask("judge_submission", payload))
		assert.ErrorIs(t, err, asynq.SkipRetry, name)
	}
	judge.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, err := readPacket(judge)
	assert.Error(t, err, "tiervnoj must not see a forged task")
	assert.Empty(t, rec.names())

	go func() {
		expectPacket(t, judge, "submission-request")
		writePacket(judge, ack)
		writePacket(judge, Packet{"name": "grading-end", "submission-id": 7})
	}()
	require.NoError(t, a.ProcessTask(ctx, asynq.NewTask("judge_submission", envelope(t, "secret", request, false))))
	assert.Equal(t, []string{"submission-acknowledged", "grading-end"}, rec.names())
}
