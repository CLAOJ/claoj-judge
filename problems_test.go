package main

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// problemServer is the backend's /internal/judge/problem/.
type problemServer struct {
	mu        sync.Mutex
	files     map[string]map[string]string // code -> name -> content
	etag      map[string]string
	downloads int
	fail      int                                  // answer this many requests with 503 first
	mangle    func(h http.Header, b []byte) []byte // breaks a download
}

func (s *problemServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, key, _ := r.BasicAuth(); key != "k" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if s.fail > 0 {
		s.fail--
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	code := filepath.Base(r.URL.Path)
	files, ok := s.files[code]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", s.etag[code])
	if r.Header.Get("If-None-Match") == s.etag[code] {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	s.downloads++
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	w.Header().Set("X-File-Count", strconv.Itoa(len(files)))
	body := buf.Bytes()
	if s.mangle != nil {
		body = s.mangle(w.Header(), body)
	}
	w.Write(body)
}

func newCache(t *testing.T) (*ProblemCache, *problemServer) {
	t.Helper()
	s := &problemServer{
		files: map[string]map[string]string{"a": {"init.yml": "archive: a.zip", "sub/c.cpp": "x"}},
		etag:  map[string]string{"a": `"1"`},
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &ProblemCache{Dir: t.TempDir(), MaxBytes: 1e9, URL: srv.URL + "/", Name: "n", Key: "k",
		Client: srv.Client(), MaxWait: 20 * time.Millisecond, Backoff: time.Millisecond}, s
}

func (c *ProblemCache) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(c.Dir, name))
	return string(b)
}

func leftovers(t *testing.T, c *ProblemCache) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(c.Dir, ".tmp-*"))
	require.NoError(t, err)
	return m
}

func TestProblemCache_DownloadsOnceAndFollowsChanges(t *testing.T) {
	c, s := newCache(t)
	ctx := context.Background()
	s.fail = 2 // a backend restart

	require.NoError(t, c.Ensure(ctx, "a"))
	assert.Equal(t, "archive: a.zip", c.read("a/init.yml"))
	assert.Equal(t, "x", c.read("a/sub/c.cpp"))
	info, err := os.Stat(filepath.Join(c.Dir, "a/sub/c.cpp"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "the engine runs as another user")

	require.NoError(t, c.Ensure(ctx, "a"))
	assert.Equal(t, 1, s.downloads, "an unchanged problem is not downloaded again")

	s.files["a"] = map[string]string{"init.yml": "archive: b.zip"}
	s.etag["a"] = `"2"`
	require.NoError(t, c.Ensure(ctx, "a"))
	assert.Equal(t, "archive: b.zip", c.read("a/init.yml"))
	assert.NoFileExists(t, filepath.Join(c.Dir, "a/sub/c.cpp"), "a file deleted on the server")

	delete(s.files, "a")
	require.NoError(t, c.Ensure(ctx, "a"))
	assert.NoDirExists(t, filepath.Join(c.Dir, "a"))
	assert.Empty(t, leftovers(t, c))
}

func TestProblemCache_BadDownloadKeepsTheOldCopy(t *testing.T) {
	c, s := newCache(t)
	ctx := context.Background()
	require.NoError(t, c.Ensure(ctx, "a"))
	s.etag["a"] = `"2"`
	s.files["a"] = map[string]string{"init.yml": "new"}
	for name, mangle := range map[string]func(http.Header, []byte) []byte{
		"cut inside a file": func(_ http.Header, b []byte) []byte { return b[:514] },
		// Reads as a complete tar with nothing in it.
		"cut before a file": func(_ http.Header, b []byte) []byte { return nil },
		"path outside": func(h http.Header, _ []byte) []byte {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			tw.WriteHeader(&tar.Header{Name: "../../evil", Size: 1})
			tw.Write([]byte("x"))
			tw.Close()
			return buf.Bytes()
		},
	} {
		s.mangle = mangle
		assert.Error(t, c.Ensure(ctx, "a"), name)
		assert.Equal(t, "archive: a.zip", c.read("a/init.yml"), name)
		assert.Empty(t, leftovers(t, c), name)
	}
	s.mangle = nil
	require.NoError(t, c.Ensure(ctx, "a"))
	assert.Equal(t, "new", c.read("a/init.yml"))
}

func TestProblemCache_RefusesBadCodesAndKeys(t *testing.T) {
	c, _ := newCache(t)
	for _, code := range []string{"", ".", "..", ".locks", "a/b", "../a"} {
		assert.Error(t, c.Ensure(context.Background(), code), code)
	}
	c.Key = "old"
	assert.ErrorIs(t, c.Ensure(context.Background(), "a"), errUnauthorized)
}

// Several agents on one host share the directory.
func TestProblemCache_SharedByAgents(t *testing.T) {
	c, s := newCache(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other := *c
			assert.NoError(t, other.Ensure(context.Background(), "a"))
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, s.downloads)
}

func TestProblemCache_EvictsUnusedLongest(t *testing.T) {
	c, s := newCache(t)
	ctx := context.Background()
	age := map[string]time.Duration{"old": 5 * time.Hour, "older": 9 * time.Hour, "recent": 2 * time.Hour, "busy": time.Minute}
	for code, d := range age {
		s.files[code] = map[string]string{"init.yml": string(make([]byte, 1000))}
		s.etag[code] = `"1"`
		require.NoError(t, c.Ensure(ctx, code))
		when := time.Now().Add(-d)
		require.NoError(t, os.Chtimes(filepath.Join(c.Dir, code, etagFile), when, when))
	}
	// What an agent killed in the middle of a download leaves.
	dead := filepath.Join(c.Dir, ".tmp-dead")
	require.NoError(t, os.Mkdir(dead, 0o755))
	require.NoError(t, os.Chtimes(dead, time.Now().Add(-3*time.Hour), time.Now().Add(-3*time.Hour)))

	c.MaxBytes = 2500 // two of them, next to the new one
	require.NoError(t, c.Ensure(ctx, "a"))
	assert.NoDirExists(t, filepath.Join(c.Dir, "older"))
	assert.NoDirExists(t, filepath.Join(c.Dir, "old"))
	assert.DirExists(t, filepath.Join(c.Dir, "recent"))
	assert.NoDirExists(t, dead)

	c.MaxBytes = 1
	c.evict()
	assert.NoDirExists(t, filepath.Join(c.Dir, "recent"))
	assert.DirExists(t, filepath.Join(c.Dir, "busy"), "it may be in use")
	assert.DirExists(t, filepath.Join(c.Dir, "a"))
}

// The data is there before the engine hears of the submission, and a task
// signed with the enroll key only is accepted.
func TestProcessTask_FetchesProblemFirst(t *testing.T) {
	a, rec, judge := newAgent(t)
	c, s := newCache(t)
	s.files["aplusb"], s.etag["aplusb"] = map[string]string{"init.yml": "x"}, `"1"`
	a.problems, a.enrollKey = c, "enroll"

	go func() {
		expectPacket(t, judge, "submission-request")
		assert.Equal(t, "x", c.read("aplusb/init.yml"))
		writePacket(judge, ack)
		writePacket(judge, Packet{"name": "grading-end", "submission-id": 7})
	}()
	require.NoError(t, a.ProcessTask(context.Background(), asynq.NewTask("judge_submission", envelope(t, "enroll", request, false))))
	assert.Equal(t, []string{"submission-acknowledged", "grading-end"}, rec.names())

	s.fail = 1 << 30 // unreachable: an error, so that asynq retries it
	assert.Error(t, a.ProcessTask(context.Background(), asynq.NewTask("judge_submission", envelope(t, "enroll", request, false))))
}
