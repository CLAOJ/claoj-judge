package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchQueues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "CONTEST1" || p != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"queues":["contest-3","judge"]}`))
	}))
	defer srv.Close()

	q, err := fetchQueues(srv.Client(), srv.URL, "CONTEST1", "k")
	require.NoError(t, err)
	assert.Equal(t, []string{"contest-3", "judge"}, q)

	_, err = fetchQueues(srv.Client(), srv.URL, "CONTEST1", "bad")
	assert.True(t, errors.Is(err, errUnauthorized))
}

func TestQueuePriorities(t *testing.T) {
	assert.Equal(t, map[string]int{"contest-3": 3, "contest-1": 2, "judge": 1},
		queuePriorities([]string{"contest-3", "contest-1", "judge"}))
	assert.Empty(t, queuePriorities(nil))
}
