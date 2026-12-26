package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"
)

// inUse protects a problem from eviction for longer than any grade can take
// (the backend's task timeout is 30 minutes).
const inUse = time.Hour

const etagFile = ".etag" // also the "last used" mark: its mtime

// ProblemCache keeps the judge data of recently graded problems in Dir, for a
// judge that has no mount of all of them. Agents on one host may share Dir.
type ProblemCache struct {
	Dir       string
	MaxBytes  int64 // soft: problems used within inUse stay
	URL       string
	Name, Key string
	Client    *http.Client
	MaxWait   time.Duration // keep retrying an unreachable backend this long
	Backoff   time.Duration
}

// Ensure makes Dir/<code> match the backend's copy. A problem the backend does
// not have is removed, and the engine then reports it as missing.
func (c *ProblemCache) Ensure(ctx context.Context, code string) error {
	if code == "" || code[0] == '.' || filepath.Base(code) != code {
		return fmt.Errorf("bad problem code %q", code)
	}
	// Other agents on this host wait here instead of downloading it too.
	unlock, err := c.lock(code, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()

	deadline := time.Now().Add(c.MaxWait)
	for {
		err := c.sync(ctx, code)
		if err == nil || errors.Is(err, errUnauthorized) || ctx.Err() != nil {
			return err
		}
		if time.Now().Add(c.Backoff).After(deadline) {
			return fmt.Errorf("problem %s: %w", code, err)
		}
		log.Printf("problem %s: %v; retrying", code, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.Backoff):
		}
	}
}

func (c *ProblemCache) sync(ctx context.Context, code string) error {
	dir := filepath.Join(c.Dir, code)
	mark := filepath.Join(dir, etagFile)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+url.PathEscape(code), nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.Name, c.Key)
	if etag, err := os.ReadFile(mark); err == nil {
		req.Header.Set("If-None-Match", string(etag))
	}
	start := time.Now()
	resp, err := c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		return os.Chtimes(mark, start, start)
	case http.StatusNotFound:
		return os.RemoveAll(dir)
	case http.StatusUnauthorized, http.StatusForbidden:
		return errUnauthorized
	case http.StatusOK:
	default:
		if unreachable(resp.StatusCode) {
			return fmt.Errorf("%w: status %d", errUnreachable, resp.StatusCode)
		}
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	tmp, err := os.MkdirTemp(c.Dir, ".tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fresh, stale := filepath.Join(tmp, "new"), filepath.Join(tmp, "old")
	size, err := unpack(resp.Body, fresh, resp.Header.Get("X-File-Count"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(fresh, etagFile), []byte(resp.Header.Get("ETag")), 0o644); err != nil {
		return err
	}
	if err := os.Rename(dir, stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(fresh, dir); err != nil {
		return err
	}
	log.Printf("problem %s: downloaded %.1f MB in %.1fs", code, float64(size)/1e6, time.Since(start).Seconds())
	c.evict()
	return nil
}

// unpack writes the tar's files under dir, readable for the judge user. count
// is how many there must be: a tar cut between two files looks complete.
func unpack(r io.Reader, dir, count string) (size int64, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	n := 0
	for tr := tar.NewReader(r); ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		if h.Typeflag != tar.TypeReg || !filepath.IsLocal(h.Name) {
			return 0, fmt.Errorf("unexpected entry %q", h.Name)
		}
		p := filepath.Join(dir, h.Name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return 0, err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, err
		}
		written, err := io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return 0, err
		}
		size += written
	}
	if strconv.Itoa(n) != count {
		return 0, fmt.Errorf("got %d of %s files", n, count)
	}
	return size, nil
}

// evict removes the problems unused for longest until Dir fits MaxBytes, and
// what killed agents left behind.
func (c *ProblemCache) evict() {
	type item struct {
		name string
		size int64
		used time.Time
	}
	var items []item
	var total int64
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		log.Printf("problem cache: %v", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".locks" {
			continue
		}
		it := item{name: e.Name()}
		mark := filepath.Join(c.Dir, e.Name(), etagFile)
		if info, err := os.Stat(mark); err == nil {
			it.used = info.ModTime()
		} else if info, err := e.Info(); err == nil {
			it.used = info.ModTime() // .tmp-*
		}
		filepath.WalkDir(filepath.Join(c.Dir, e.Name()), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					it.size += info.Size()
				}
			}
			return nil
		})
		total += it.size
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].used.Before(items[j].used) })
	for _, it := range items {
		if time.Since(it.used) < inUse {
			break
		}
		left := it.name[0] == '.'
		if total <= c.MaxBytes && !left {
			continue
		}
		unlock, err := c.lock(it.name, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			continue // another agent is about to use it
		}
		if err := os.RemoveAll(filepath.Join(c.Dir, it.name)); err != nil {
			log.Printf("problem cache: %v", err)
		} else {
			total -= it.size
		}
		unlock()
	}
	if total > c.MaxBytes {
		log.Printf("problem cache: %.1f GB in use, over the %.1f GB limit", float64(total)/1e9, float64(c.MaxBytes)/1e9)
	}
}

func (c *ProblemCache) lock(code string, how int) (unlock func(), err error) {
	return lockFile(c.Dir, code, how)
}

// lockFile takes a lock that all agents sharing dir see. The files are never
// deleted: a lock on a deleted file would not exclude the next one.
func lockFile(dir, name string, how int) (unlock func(), err error) {
	dir = filepath.Join(dir, ".locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(filepath.Join(dir, name), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(fd, how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		syscall.Close(fd)
		return nil, err
	}
	return func() { syscall.Close(fd) }, nil // closing releases it
}
