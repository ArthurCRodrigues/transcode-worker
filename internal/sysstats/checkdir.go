package sysstats

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrTimeout means a directory check did not finish in time. On a network
// share this almost always means the mount is hung (NAS rebooting, Wi-Fi gone).
var ErrTimeout = errors.New("check timed out")

// DefaultCheckTimeout is used by CheckDir when timeout <= 0.
const DefaultCheckTimeout = 5 * time.Second

// ProbePrefix starts the name of the small file CheckDir creates and removes
// when write is true: ".transcode-worker-probe-<pid>-<random>".
const ProbePrefix = ".transcode-worker-probe-"

// CheckDir verifies dir exists and is a directory (and, with write, that a
// small file can be created and removed) within timeout. A hung network mount
// (stale NFS/SMB) must not block the caller past timeout: run the probe in a
// goroutine and abandon it on timeout. Returns an error describing the problem.
//
// Calling it every few seconds against a hung mount does not pile up
// goroutines: there is at most one probe in flight per (dir, write) pair.
// Concurrent callers share it, and once a probe has timed out every call
// fails fast with ErrTimeout until that probe finally returns.
func CheckDir(ctx context.Context, dir string, write bool, timeout time.Duration) error {
	return defaultChecker.check(ctx, dir, write, timeout)
}

var defaultChecker = newChecker(probeDir)

type probeKey struct {
	dir   string
	write bool
}

type probe struct {
	done    chan struct{}
	err     error // set before done is closed
	started time.Time
	hung    bool // a caller gave up waiting; guarded by checker.mu
}

type checker struct {
	probe    func(dir string, write bool) error
	mu       sync.Mutex
	inflight map[probeKey]*probe
}

func newChecker(fn func(dir string, write bool) error) *checker {
	return &checker{probe: fn, inflight: make(map[probeKey]*probe)}
}

func (c *checker) check(ctx context.Context, dir string, write bool, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	key := probeKey{filepath.Clean(dir), write}

	c.mu.Lock()
	p := c.inflight[key]
	if p != nil && p.hung {
		stuck := time.Since(p.started).Round(time.Second)
		c.mu.Unlock()
		return fmt.Errorf("%s: %w: a previous check has been stuck for %s (network share hung?)", dir, ErrTimeout, stuck)
	}
	if p == nil {
		p = &probe{done: make(chan struct{}), started: time.Now()}
		c.inflight[key] = p
		go c.run(key, p)
	}
	c.mu.Unlock()

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-p.done:
		return p.err
	case <-t.C:
		c.mu.Lock()
		p.hung = true
		c.mu.Unlock()
		return fmt.Errorf("%s: %w after %s (network share hung?)", dir, ErrTimeout, timeout)
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", dir, ctx.Err())
	}
}

// run executes one probe; it may block for minutes inside the kernel.
func (c *checker) run(key probeKey, p *probe) {
	err := c.probe(key.dir, key.write)
	c.mu.Lock()
	p.err = err
	if c.inflight[key] == p {
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	close(p.done)
}

// probeDir is the real check. It lists the directory (not just stat) because
// network filesystems often answer stat from an attribute cache, which would
// hide a dead server.
func probeDir(dir string, write bool) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	_, err = d.Readdirnames(1)
	_ = d.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("list %s: %w", dir, err)
	}
	if !write {
		return nil
	}

	name := filepath.Join(dir, fmt.Sprintf("%s%d-%08x", ProbePrefix, os.Getpid(), rand.Uint32()))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%s is not writable: %w", dir, err)
	}
	_, werr := f.Write([]byte("ok\n"))
	cerr := f.Close() // SMB/NFS report write errors on close
	rerr := os.Remove(name)
	if err := errors.Join(werr, cerr); err != nil {
		return fmt.Errorf("%s: write test file: %w", dir, err)
	}
	if rerr != nil {
		return fmt.Errorf("%s: delete test file: %w", dir, rerr)
	}
	return nil
}
