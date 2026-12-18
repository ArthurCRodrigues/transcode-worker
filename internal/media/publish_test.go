package media

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

var quiet = slog.New(slog.DiscardHandler)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestPublishRenditionReplacesExisting(t *testing.T) {
	src, nas := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"index.m3u8": "new", "segment_00000.ts": "0123456789"})
	dest := filepath.Join(nas, "movie", "720p")
	writeFiles(t, dest, map[string]string{"index.m3u8": "old", "segment_00000.ts": "old", "segment_00001.ts": "stale"})

	n, err := publishRendition(context.Background(), quiet, fastRetry, src, dest, "job-1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 13 {
		t.Errorf("wrote %d bytes, want 13", n)
	}
	if got := listDir(t, dest); !slices.Equal(got, []string{"index.m3u8", "segment_00000.ts"}) {
		t.Errorf("dest holds %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "index.m3u8")); string(b) != "new" {
		t.Errorf("playlist = %q", b)
	}
	if got := listDir(t, filepath.Join(nas, "movie")); !slices.Equal(got, []string{"720p"}) {
		t.Errorf("leftovers next to dest: %v", got)
	}
}

func TestPublishRenditionCreatesParents(t *testing.T) {
	src, nas := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"index.m3u8": "x"})
	dest := filepath.Join(nas, "a", "b", "c", "720p")
	if _, err := publishRendition(context.Background(), quiet, fastRetry, src, dest, "job-1"); err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(dest, "index.m3u8"))
}

func TestPublishRenditionStaleStagingAndOld(t *testing.T) {
	// A previous attempt of the same job crashed after staging and after
	// moving dest aside while a newer dest already existed.
	src, nas := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"index.m3u8": "new"})
	dest := filepath.Join(nas, "720p")
	writeFiles(t, dest, map[string]string{"index.m3u8": "current"})
	writeFiles(t, dest+".staging-job-1", map[string]string{"junk.ts": "partial"})
	writeFiles(t, dest+".old-job-1", map[string]string{"index.m3u8": "ancient"})
	if _, err := publishRendition(context.Background(), quiet, fastRetry, src, dest, "job-1"); err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, nas); !slices.Equal(got, []string{"720p"}) {
		t.Errorf("leftovers: %v", got)
	}
	if got := listDir(t, dest); !slices.Equal(got, []string{"index.m3u8"}) {
		t.Errorf("dest: %v", got)
	}
}

func TestPublishRenditionFailureLeavesOldIntact(t *testing.T) {
	src, nas := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"index.m3u8": "new"})
	// The parent of dest is a file: MkdirAll fails on every attempt.
	blocker := filepath.Join(nas, "movie")
	if err := os.WriteFile(blocker, []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := publishRendition(context.Background(), quiet, fastRetry, src, filepath.Join(blocker, "720p"), "job-1")
	if err == nil {
		t.Fatal("expected failure")
	}
	if got := listDir(t, nas); !slices.Equal(got, []string{"movie"}) {
		t.Errorf("leftovers: %v", got)
	}
}

func TestPublishRenditionCancelled(t *testing.T) {
	src, nas := t.TempDir(), t.TempDir()
	writeFiles(t, src, map[string]string{"index.m3u8": "new"})
	dest := filepath.Join(nas, "720p")
	writeFiles(t, dest, map[string]string{"index.m3u8": "old"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := publishRendition(ctx, quiet, fastRetry, src, dest, "job-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "index.m3u8")); string(b) != "old" {
		t.Errorf("old rendition damaged: %q", b)
	}
	if got := listDir(t, nas); !slices.Equal(got, []string{"720p"}) {
		t.Errorf("leftovers: %v", got)
	}
}

func TestRemovePublishLeftovers(t *testing.T) {
	nas := t.TempDir()
	// Crash between "dest -> old" and "staging -> dest": dest is missing.
	a := filepath.Join(nas, "a", "720p")
	writeFiles(t, a+".old-job-7", map[string]string{"index.m3u8": "last good"})
	writeFiles(t, a+".staging-job-7", map[string]string{"index.m3u8": "half"})
	// Crash after the swap but before removing old: dest is fine.
	b := filepath.Join(nas, "b", "720p")
	writeFiles(t, b, map[string]string{"index.m3u8": "new"})
	writeFiles(t, b+".old-job-7", map[string]string{"index.m3u8": "previous"})
	// Leftovers of another job are not ours to touch.
	writeFiles(t, b+".staging-job-8", map[string]string{"index.m3u8": "other job"})
	// Nothing to do at all.
	c := filepath.Join(nas, "c", "720p")

	if err := RemovePublishLeftovers([]string{a, b, c}, "job-7"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(a, "index.m3u8")); string(got) != "last good" {
		t.Errorf("a not restored: %q", got)
	}
	if got := listDir(t, filepath.Join(nas, "a")); !slices.Equal(got, []string{"720p"}) {
		t.Errorf("a leftovers: %v", got)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "index.m3u8")); string(got) != "new" {
		t.Errorf("b damaged: %q", got)
	}
	if got := listDir(t, filepath.Join(nas, "b")); !slices.Equal(got, []string{"720p", "720p.staging-job-8"}) {
		t.Errorf("b leftovers: %v", got)
	}
	mustNotExist(t, c)

	if err := RemovePublishLeftovers([]string{a}, "../evil"); err == nil {
		t.Error("invalid job id accepted")
	}
	if err := RemovePublishLeftovers([]string{"relative/dir"}, "job-7"); err == nil {
		t.Error("relative dest accepted")
	}
}

func TestRenameIdempotent(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFiles(t, src, nil)
	if err := renameIdempotent(src, dst); err != nil {
		t.Fatal(err)
	}
	// A retried rename whose first attempt succeeded (lost reply).
	if err := renameIdempotent(src, dst); err != nil {
		t.Fatalf("retry of a completed rename: %v", err)
	}
	if err := renameIdempotent(filepath.Join(dir, "nope"), filepath.Join(dir, "nope2")); err == nil {
		t.Fatal("rename of a missing dir succeeded")
	}
}

func TestRetryPolicy(t *testing.T) {
	calls := 0
	err := fastRetry.do(context.Background(), quiet, "op", func() error {
		calls++
		if calls < 3 {
			return errors.New("blip")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	calls = 0
	err = fastRetry.do(context.Background(), quiet, "op", func() error { calls++; return errors.New("down") })
	if err == nil || calls != fastRetry.Attempts {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	slow := retryPolicy{Attempts: 5, Min: time.Hour, Max: time.Hour}
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	err = slow.do(ctx, quiet, "op", func() error { calls++; return errors.New("down") })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestCleanupOrphans(t *testing.T) {
	temp := t.TempDir()
	tr := New(Options{TempDir: temp}, nil)
	for _, id := range []string{"job-a", "job-b", "job-c"} {
		if err := prepareWorkDir(tr.WorkDir(id)); err != nil {
			t.Fatal(err)
		}
	}
	// Not ours: no marker. Must survive even though the name looks like a job.
	writeFiles(t, filepath.Join(temp, "Documents"), map[string]string{"taxes.pdf": "important"})
	writeFiles(t, temp, map[string]string{"notes.txt": "x"})
	// A symlink to a marked dir elsewhere must not be followed.
	outside := t.TempDir()
	if err := prepareWorkDir(filepath.Join(outside, "victim")); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(temp, "link")); err != nil {
			t.Fatal(err)
		}
	}

	if err := tr.CleanupOrphans("job-b", tr.WorkDir("job-c")); err != nil {
		t.Fatal(err)
	}
	want := []string{"Documents", "job-b", "job-c", "notes.txt"}
	if runtime.GOOS != "windows" {
		want = []string{"Documents", "job-b", "job-c", "link", "notes.txt"}
	}
	if got := listDir(t, temp); !slices.Equal(got, want) {
		t.Errorf("temp holds %v, want %v", got, want)
	}
	mustExist(t, filepath.Join(outside, "victim", scratchMarker))

	// A missing temp dir is not an error.
	if err := New(Options{TempDir: filepath.Join(temp, "nope")}, nil).CleanupOrphans(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkDir(t *testing.T) {
	tr := New(Options{TempDir: "/var/tmp/tw/"}, nil)
	if runtime.GOOS != "windows" && tr.WorkDir("job-1") != "/var/tmp/tw/job-1" {
		t.Errorf("WorkDir = %q", tr.WorkDir("job-1"))
	}
	if d := New(Options{}, nil).WorkDir("j"); filepath.Dir(d) != filepath.Join(os.TempDir(), "transcode-worker") {
		t.Errorf("default WorkDir = %q", d)
	}
}

func TestPublishKeySeparatesWorkers(t *testing.T) {
	a, b := PublishKey("job-1", "moms-pc"), PublishKey("job-1", `DESKTOP/ÄB C`)
	if a == b || a != "job-1.moms-pc" || PublishKey("job-1", "") != "job-1" {
		t.Fatalf("keys: %q %q", a, b)
	}
	if !publishKeyPattern.MatchString(b) {
		t.Fatalf("sanitized key %q is not a safe name", b)
	}
	if err := RemovePublishLeftovers([]string{t.TempDir()}, "../x"); err == nil {
		t.Fatal("unsafe key accepted")
	}
}
