// Package store is the worker's small durable state on local disk:
//   - an outbox of job results not yet acknowledged by the orchestrator, so a
//     finished transcode is never lost to a network blip or a reboot;
//   - a marker for the job in progress, so a crash/power cut is detected and
//     reported (and leftovers cleaned) on the next start;
//   - an instance lock so two workers never share one state directory.
//
// OWNER: agent B. Keep the exported API stable (additions are fine).
// All writes are atomic (internal/fsutil.WriteFileAtomic). Job IDs are
// validated with protocol.ValidateJobID before being used in file names.
//
// Layout of the state directory:
//
//	lock                  instance lock; contains the holder's PID
//	active-job.json       marker for the job in progress (absent when idle)
//	outbox/<job_id>.json  results waiting for acknowledgement
//	outbox/*.corrupt      unreadable entries moved aside for a human to inspect
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/fsutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// ErrLocked means another live worker process holds the state directory.
var ErrLocked = errors.New("another transcode-worker instance is using this state directory")

// ErrClosed is returned by methods called after Close.
var ErrClosed = errors.New("store is closed")

// errWouldBlock is returned by lockFile when another process holds the lock.
var errWouldBlock = errors.New("lock is held")

// ErrCorrupt wraps errors about state files that could not be parsed (they
// are renamed to *.corrupt so the next call starts clean).
var ErrCorrupt = errors.New("corrupt state file")

const (
	lockName      = "lock"
	activeName    = "active-job.json"
	outboxDir     = "outbox"
	resultExt     = ".json"
	corruptExt    = ".corrupt"
	staleTempAge  = time.Hour
	filePerm      = 0o600
	dirPerm       = 0o700
	tempMarker    = ".tmp-" // fsutil.WriteFileAtomic temp files: ".<name>.tmp-<random>"
	maxResultSize = 16 << 20
)

// Store is safe for concurrent use.
type Store struct {
	dir    string
	mu     sync.Mutex
	lock   *os.File
	closed bool
	log    *slog.Logger
	now    func() time.Time
}

// Open creates the directory layout if needed and takes the instance lock
// (flock on Unix, LockFileEx on Windows; released automatically if the process dies).
func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("store: empty state directory")
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(filepath.Join(dir, outboxDir), dirPerm); err != nil {
		return nil, fmt.Errorf("store: create state directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return nil, fmt.Errorf("store: open lock file: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errWouldBlock) {
			if pid := readPID(filepath.Join(dir, lockName)); pid > 0 {
				return nil, fmt.Errorf("%w (%s, held by pid %d)", ErrLocked, dir, pid)
			}
			return nil, fmt.Errorf("%w (%s)", ErrLocked, dir)
		}
		return nil, fmt.Errorf("store: lock %s: %w", dir, err)
	}
	// We own the directory now: record our PID for the error message above.
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	s := &Store{dir: dir, lock: f, log: slog.New(slog.DiscardHandler), now: time.Now}
	// With the lock held no other writer exists, so any temp file is a
	// leftover from a crash mid-write.
	s.removeTemps(dir, 0)
	s.removeTemps(filepath.Join(dir, outboxDir), 0)
	return s, nil
}

// SetLogger sets where notable events (quarantined files, stale temp files)
// are logged. Default: discarded.
func (s *Store) SetLogger(l *slog.Logger) {
	if l == nil {
		return
	}
	s.mu.Lock()
	s.log = l
	s.mu.Unlock()
}

func readPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// Dir returns the state directory.
func (s *Store) Dir() string { return s.dir }

// Close releases the instance lock. It is safe to call more than once.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	uerr := unlockFile(s.lock)
	cerr := s.lock.Close()
	return errors.Join(uerr, cerr)
}

// PendingResult is a finalize request waiting for acknowledgement.
type PendingResult struct {
	JobID     string                   `json:"job_id"`
	Request   protocol.FinalizeRequest `json:"request"`
	CreatedAt time.Time                `json:"created_at"`
	Attempts  int                      `json:"attempts"`
	LastError string                   `json:"last_error,omitempty"`
}

func (s *Store) resultPath(jobID string) (string, error) {
	if err := protocol.ValidateJobID(jobID); err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	return filepath.Join(s.dir, outboxDir, jobID+resultExt), nil
}

// EnqueueResult persists r (replacing any pending result for the same job).
// A zero CreatedAt is set to now. The file is durable when this returns.
func (s *Store) EnqueueResult(r PendingResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueueLocked(r)
}

// EnqueueResultIfAbsent persists r only if no result for the job is pending
// and reports whether it did. Crash recovery uses it so a "worker restarted"
// failure can never overwrite a COMPLETED result that was saved just before
// the crash.
func (s *Store) EnqueueResultIfAbsent(r PendingResult) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.resultPath(r.JobID)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(p); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("store: %w", err)
	}
	if err := s.enqueueLocked(r); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) enqueueLocked(r PendingResult) error {
	if s.closed {
		return ErrClosed
	}
	p, err := s.resultPath(r.JobID)
	if err != nil {
		return err
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = s.now().UTC()
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("store: encode result %s: %w", r.JobID, err)
	}
	if err := fsutil.WriteFileAtomic(p, data, filePerm); err != nil {
		return fmt.Errorf("store: save result %s: %w", r.JobID, err)
	}
	return nil
}

// PendingResults returns all pending results, oldest first (by CreatedAt,
// then job ID). Corrupt entries are moved aside (renamed *.corrupt) and
// skipped, never returned. Temp files left by a crash are ignored, and
// deleted once they are over an hour old. Entries that cannot be read for
// other reasons (e.g. permissions) are skipped and logged.
func (s *Store) PendingResults() ([]PendingResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	dir := filepath.Join(s.dir, outboxDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("store: read outbox: %w", err)
	}
	var out []PendingResult
	sawTemp := false
	for _, e := range entries {
		name := e.Name()
		if isTemp(name) {
			sawTemp = true
			continue
		}
		if e.IsDir() || !strings.HasSuffix(name, resultExt) {
			continue // *.corrupt and strangers
		}
		path := filepath.Join(dir, name)
		r, err := readResult(path, strings.TrimSuffix(name, resultExt))
		if errors.Is(err, ErrCorrupt) {
			s.quarantine(path, err)
			continue
		}
		if err != nil {
			s.log.Warn("skipping unreadable outbox entry", "path", path, "error", err)
			continue
		}
		out = append(out, r)
	}
	if sawTemp {
		s.removeTemps(dir, staleTempAge)
	}
	slices.SortFunc(out, func(a, b PendingResult) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	return out, nil
}

func readResult(path, wantID string) (PendingResult, error) {
	var r PendingResult
	fi, err := os.Stat(path)
	if err != nil {
		return r, err
	}
	if fi.Size() > maxResultSize {
		return r, fmt.Errorf("%w: %s is %d bytes", ErrCorrupt, path, fi.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("%w: %s: %w", ErrCorrupt, path, err)
	}
	if r.JobID != wantID || protocol.ValidateJobID(r.JobID) != nil {
		return r, fmt.Errorf("%w: %s: job_id %q does not match the file name", ErrCorrupt, path, r.JobID)
	}
	return r, nil
}

// quarantine renames a corrupt file to *.corrupt (best effort) so it is kept
// for inspection but never read again.
func (s *Store) quarantine(path string, cause error) {
	if err := os.Rename(path, path+corruptExt); err != nil {
		s.log.Error("cannot move corrupt state file aside", "path", path, "error", err)
		return
	}
	s.log.Warn("moved corrupt state file aside", "path", path+corruptExt, "error", cause)
}

func isTemp(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, tempMarker)
}

// removeTemps deletes WriteFileAtomic leftovers in dir older than minAge.
func (s *Store) removeTemps(dir string, minAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !isTemp(e.Name()) {
			continue
		}
		if minAge > 0 {
			info, err := e.Info()
			if err != nil || s.now().Sub(info.ModTime()) < minAge {
				continue
			}
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			s.log.Info("removed leftover temp file", "path", filepath.Join(dir, e.Name()))
		}
	}
}

// HasPendingResult reports whether a result for jobID awaits delivery.
func (s *Store) HasPendingResult(jobID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	p, err := s.resultPath(jobID)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("store: %w", err)
	}
}

// AckResult removes a delivered (or permanently rejected) result. Missing is not an error.
func (s *Store) AckResult(jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	p, err := s.resultPath(jobID)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: ack %s: %w", jobID, err)
	}
	// Not synced: if the removal is lost in a crash the result is simply
	// delivered again, and finalize is idempotent.
	return nil
}

// ActiveJob records the job in progress.
type ActiveJob struct {
	JobID     string    `json:"job_id"`
	AttemptID string    `json:"attempt_id,omitempty"` // echoed in the crash-recovery result
	StartedAt time.Time `json:"started_at"`
	WorkDir   string    `json:"work_dir"`            // local scratch dir of the job
	DestDirs  []string  `json:"dest_dirs,omitempty"` // absolute NAS rendition dirs (for leftover cleanup)
	PID       int       `json:"pid,omitempty"`       // ffmpeg PID while it runs (for orphan reaping)
}

// SetActiveJob writes (or overwrites) the marker.
func (s *Store) SetActiveJob(a ActiveJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if err := protocol.ValidateJobID(a.JobID); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return fmt.Errorf("store: encode active job: %w", err)
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(s.dir, activeName), data, filePerm); err != nil {
		return fmt.Errorf("store: save active job: %w", err)
	}
	return nil
}

// ActiveJob returns the marker, or (nil, nil) when there is none. A marker
// that cannot be parsed is moved aside and reported as an error wrapping
// ErrCorrupt (the next call returns (nil, nil)); callers should log it and
// carry on, since the orchestrator's lease covers the lost job anyway.
func (s *Store) ActiveJob() (*ActiveJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	path := filepath.Join(s.dir, activeName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read active job: %w", err)
	}
	var a ActiveJob
	if err := json.Unmarshal(data, &a); err != nil || protocol.ValidateJobID(a.JobID) != nil {
		cerr := fmt.Errorf("%w: %s: %w", ErrCorrupt, path, err)
		if err == nil {
			cerr = fmt.Errorf("%w: %s: invalid job_id %q", ErrCorrupt, path, a.JobID)
		}
		s.quarantine(path, cerr)
		return nil, cerr
	}
	return &a, nil
}

// ClearActiveJob removes the marker. Missing is not an error. The removal is
// made durable (directory fsync where supported) so a crash right after a
// job finished is not mistaken for a crash during it.
func (s *Store) ClearActiveJob() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if err := os.Remove(filepath.Join(s.dir, activeName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: clear active job: %w", err)
	}
	syncDir(s.dir)
	return nil
}

// syncDir makes a removal durable where the OS supports syncing directories.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
