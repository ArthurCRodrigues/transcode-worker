package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/backoff"
	"github.com/ArthurCRodrigues/transcode-worker/internal/fsutil"
)

// Suffixes of the sibling directories used while swapping a rendition in.
const (
	stagingSuffix = ".staging-"
	oldSuffix     = ".old-"
	copyBufSize   = 1 << 20
)

// retryPolicy controls how NAS operations are retried. SMB and NFS shares
// blip (Wi-Fi roaming, a NAS disk spinning up), and on Windows a rename
// fails while a player has a file in the directory open.
type retryPolicy struct {
	Attempts int
	Min, Max time.Duration
}

var defaultRetry = retryPolicy{Attempts: 4, Min: 500 * time.Millisecond, Max: 5 * time.Second}

// do runs op until it succeeds, attempts run out or ctx ends.
func (p retryPolicy) do(ctx context.Context, log *slog.Logger, what string, op func() error) error {
	b := backoff.New(p.Min, p.Max)
	var err error
	for attempt := 1; ; attempt++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = op(); err == nil {
			return nil
		}
		if attempt >= p.Attempts {
			return fmt.Errorf("%s: %w", what, err)
		}
		d := b.Next()
		log.Debug("NAS operation failed, retrying", "op", what, "attempt", attempt, "in", d, "err", err)
		if serr := backoff.Sleep(ctx, d); serr != nil {
			return serr
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// pathState is exists with errors: (false, nil) only when path is
// definitely absent, so callers never act on a guess when the NAS errors.
func pathState(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// renameIdempotent renames src to dst and treats "src is gone and dst is
// there" as success, so a rename whose reply was lost on the network and is
// then retried does not fail.
func renameIdempotent(src, dst string) error {
	err := os.Rename(src, dst)
	if err != nil && !exists(src) && exists(dst) {
		return nil
	}
	return err
}

// publishRendition copies the finished rendition in src (local scratch) to
// dest on the NAS without ever exposing a partial rendition:
//
//  1. copy into <dest>.staging-<job> (a fresh sibling of dest)
//  2. rename dest -> <dest>.old-<job>    (only if dest exists)
//  3. rename staging -> dest
//  4. remove <dest>.old-<job>
//
// Readers see either the complete old rendition or the complete new one;
// between 2 and 3 dest is briefly missing, and a crash there is repaired by
// RemovePublishLeftovers (which renames .old back). Every step is retried.
func publishRendition(ctx context.Context, log *slog.Logger, rp retryPolicy, src, dest, jobID string) (int64, error) {
	staging := dest + stagingSuffix + jobID
	old := dest + oldSuffix + jobID
	var written int64

	err := rp.do(ctx, log, "create "+filepath.Dir(dest), func() error {
		return os.MkdirAll(filepath.Dir(dest), 0o755)
	})
	if err == nil {
		err = rp.do(ctx, log, "copy to "+staging, func() error {
			if err := os.RemoveAll(staging); err != nil {
				return err
			}
			n, err := copyDir(ctx, src, staging)
			written = n
			return err
		})
	}
	if err == nil && exists(old) {
		// Leftover from an earlier crashed attempt of this job. Whatever it
		// holds is superseded by the rendition being published.
		err = rp.do(ctx, log, "remove "+old, func() error { return os.RemoveAll(old) })
	}
	if err == nil && exists(dest) {
		err = rp.do(ctx, log, "move aside "+dest, func() error { return renameIdempotent(dest, old) })
	}
	if err == nil {
		err = rp.do(ctx, log, "rename into "+dest, func() error { return renameIdempotent(staging, dest) })
	}
	if err != nil {
		// Put things back as they were: drop staging, restore the previous
		// rendition if it was moved aside. Uses a fresh context so this also
		// happens when ctx was cancelled.
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if cerr := removeLeftovers(cctx, log, rp, dest, jobID); cerr != nil {
			log.Warn("could not clean up after failed publish", "dest", dest, "err", cerr)
		}
		return 0, err
	}
	if rerr := rp.do(ctx, log, "remove "+old, func() error { return os.RemoveAll(old) }); rerr != nil {
		// dest is complete; a stale .old dir is harmless and is removed by
		// RemovePublishLeftovers or the next publish of this job.
		log.Warn("could not remove previous rendition", "dir", old, "err", rerr)
	}
	return written, nil
}

// copyDir copies the regular files of src (recursively) into dst, which must
// not exist. Close errors are checked: on network filesystems that is where
// write errors surface.
func copyDir(ctx context.Context, src, dst string) (int64, error) {
	buf := make([]byte, copyBufSize)
	var total int64
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.Mkdir(target, 0o755)
		case !d.Type().IsRegular():
			return nil // ffmpeg writes only regular files; skip anything else
		}
		n, err := copyFile(path, target, buf)
		total += n
		return err
	})
	return total, err
}

func copyFile(src, dst string, buf []byte) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	// Hide ReaderFrom/WriterTo so the large buffer is really used: big writes
	// are much faster than 32 KiB ones over SMB.
	n, err := io.CopyBuffer(struct{ io.Writer }{out}, struct{ io.Reader }{in}, buf)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// writeMaster writes the master playlist atomically, retrying NAS errors.
func writeMaster(ctx context.Context, log *slog.Logger, rp retryPolicy, path string, data []byte) error {
	return rp.do(ctx, log, "write "+path, func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return fsutil.WriteFileAtomic(path, data, 0o644)
	})
}

// RemovePublishLeftovers deletes staging dirs a crash mid-publish may have
// left next to destDirs for jobID. Never touches completed renditions.
//
// If a crash happened between moving the previous rendition aside and
// renaming the new one in, dest is missing and <dest>.old-<job> holds the
// last good rendition: it is renamed back rather than deleted.
//
// jobID is the key used when publishing: PublishKey(jobID, workerID).
func RemovePublishLeftovers(destDirs []string, jobID string) error {
	if !publishKeyPattern.MatchString(jobID) {
		return fmt.Errorf("invalid publish key %q", jobID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	log := slog.New(slog.DiscardHandler)
	var errs []error
	for _, d := range destDirs {
		if d == "" || !filepath.IsAbs(d) {
			errs = append(errs, fmt.Errorf("dest dir %q is not absolute", d))
			continue
		}
		errs = append(errs, removeLeftovers(ctx, log, defaultRetry, filepath.Clean(d), jobID))
	}
	return errors.Join(errs...)
}

// publishKeyPattern accepts a job id optionally followed by ".<worker>". It is
// only ever appended to a directory name, never used as a path component.
var publishKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,191}$`)

// PublishKey names a job's staging dirs for one worker: "<job>.<worker>",
// or just "<job>" when workerID is empty. The worker part is sanitized.
func PublishKey(jobID, workerID string) string {
	if workerID == "" {
		return jobID
	}
	b := []byte(workerID)
	if len(b) > 48 {
		b = b[:48]
	}
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			b[i] = '-'
		}
	}
	return jobID + "." + string(b)
}

func removeLeftovers(ctx context.Context, log *slog.Logger, rp retryPolicy, dest, jobID string) error {
	staging := dest + stagingSuffix + jobID
	old := dest + oldSuffix + jobID
	err := rp.do(ctx, log, "remove "+staging, func() error { return os.RemoveAll(staging) })
	var oldThere, destThere bool
	if serr := rp.do(ctx, log, "stat "+old, func() (e error) {
		if oldThere, e = pathState(old); e != nil {
			return e
		}
		destThere, e = pathState(dest)
		return e
	}); serr != nil || !oldThere {
		return errors.Join(err, serr)
	}
	if destThere {
		return errors.Join(err, rp.do(ctx, log, "remove "+old, func() error { return os.RemoveAll(old) }))
	}
	return errors.Join(err, rp.do(ctx, log, "restore "+dest, func() error { return renameIdempotent(old, dest) }))
}
