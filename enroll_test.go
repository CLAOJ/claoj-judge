package main

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnrolledKey(t *testing.T) {
	// printf %s "Vịt 1" | openssl dgst -sha256 -hmac 0123456789abcdef0123456789abcdef
	// The backend must get the same value.
	assert.Equal(t, "bdd4204678c7a9719f3e854ec19bef2e6e3ee1a9117782a27ec5b29f19316926", enrolledKey("0123456789abcdef0123456789abcdef", "Vịt 1"))
}

func TestRegister(t *testing.T) {
	codes := []int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, key, _ := r.BasicAuth()
		assert.Equal(t, "POST Vịt 1 k", r.Method+" "+name+" "+key)
		w.WriteHeader(codes[0])
		codes = codes[1:]
	}))
	defer srv.Close()
	reg := func(answers ...int) error {
		codes = answers
		err := register(srv.Client(), srv.URL, "Vịt 1", "k", 50*time.Millisecond, time.Millisecond)
		assert.Empty(t, codes, "answers not asked for")
		return err
	}
	assert.NoError(t, reg(204))
	assert.NoError(t, reg(502, 503, 204), "a backend that is starting")
	for _, refused := range []int{401, 404, 409} {
		assert.Error(t, reg(refused), refused)
	}
	assert.Error(t, register(http.DefaultClient, "http://127.0.0.1:1", "x", "k", 5*time.Millisecond, time.Millisecond))
}

func TestExpandName(t *testing.T) {
	dir := t.TempDir()
	got, err := expandName("Vịt Con", "/nonexistent")
	require.NoError(t, err)
	assert.Equal(t, "Vịt Con", got)

	// Another replica, on its own descriptor as in another process.
	release, err := lockFile(dir, "replica 1", syscall.LOCK_EX|syscall.LOCK_NB)
	require.NoError(t, err)
	for _, want := range []string{"xa-2", "xa-3"} {
		got, err = expandName("xa-{n}", dir)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	release() // it stopped; its number is free for the container that replaces it
	runtime.GC()
	got, err = expandName("xa-{n}", dir)
	require.NoError(t, err)
	assert.Equal(t, "xa-1", got)

	_, err = expandName("xa-{n}", "/proc")
	assert.Error(t, err)
}

func TestWithoutSecrets(t *testing.T) {
	assert.Equal(t, []string{"PATH=/bin", "JUDGE_NAME=a", "X=JUDGE_KEY=1"},
		withoutSecrets([]string{"PATH=/bin", "JUDGE_KEY=s", "JUDGE_NAME=a", "JUDGE_ENROLL_KEY=s=t", "REDIS_PASSWORD=", "X=JUDGE_KEY=1"}))
}
