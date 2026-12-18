package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// holdLockEnv makes the test binary act as a second worker process that holds
// the lock on the given directory until killed or its stdin is closed.
const holdLockEnv = "STORE_TEST_HOLD_LOCK"

func TestMain(m *testing.M) {
	if dir := os.Getenv(holdLockEnv); dir != "" {
		s, err := Open(dir)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println("locked")
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = s.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func result(id string, created time.Time) PendingResult {
	return PendingResult{
		JobID:     id,
		CreatedAt: created,
		Request: protocol.FinalizeRequest{
			WorkerID: "pc", Status: protocol.JobCompleted, ManifestURL: "/out/" + id + "/master.m3u8",
			Renditions: []protocol.RenditionResult{{Resolution: "720p", PlaylistURL: "/out/720p/index.m3u8", Encoder: "libx264"}},
			Metrics:    protocol.JobMetrics{TotalTimeMS: 1234},
		},
	}
}

func TestLayoutAndLockFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "nested")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Dir() != dir {
		t.Fatalf("Dir %q", s.Dir())
	}
	if fi, err := os.Stat(filepath.Join(dir, "outbox")); err != nil || !fi.IsDir() {
		t.Fatalf("outbox missing: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "lock"))
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("lock file %q %v", b, err)
	}
	if _, err := Open(""); err == nil {
		t.Fatal("empty dir accepted")
	}
}

func TestResultRoundTripAndOrdering(t *testing.T) {
	s := open(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, r := range []PendingResult{
		result("c", base.Add(2*time.Second)),
		result("b", base),
		result("a", base), // tie with b: ordered by job id
		result("d", base.Add(time.Second)),
	} {
		if err := s.EnqueueResult(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.PendingResults()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.JobID)
	}
	if strings.Join(ids, ",") != "a,b,d,c" {
		t.Fatalf("order %v", ids)
	}
	if got[0].Request.ManifestURL != "/out/a/master.m3u8" || got[0].Request.Renditions[0].Encoder != "libx264" ||
		got[0].Request.Metrics.TotalTimeMS != 1234 || !got[0].CreatedAt.Equal(base) {
		t.Fatalf("round trip lost data: %+v", got[0])
	}

	// Replace on enqueue (e.g. bump attempts after a failed delivery).
	r := got[0]
	r.Attempts, r.LastError = 3, "connection refused"
	if err := s.EnqueueResult(r); err != nil {
		t.Fatal(err)
	}
	got, _ = s.PendingResults()
	if len(got) != 4 || got[0].Attempts != 3 || got[0].LastError != "connection refused" {
		t.Fatalf("replace failed: %+v", got)
	}

	if ok, err := s.HasPendingResult("a"); !ok || err != nil {
		t.Fatalf("HasPendingResult a: %v %v", ok, err)
	}
	if err := s.AckResult("a"); err != nil {
		t.Fatal(err)
	}
	if err := s.AckResult("a"); err != nil {
		t.Fatalf("acking a missing result must be fine: %v", err)
	}
	if ok, _ := s.HasPendingResult("a"); ok {
		t.Fatal("a still pending after ack")
	}
	if got, _ = s.PendingResults(); len(got) != 3 {
		t.Fatalf("want 3 left, got %d", len(got))
	}
}

func TestEnqueueSetsCreatedAt(t *testing.T) {
	s := open(t)
	if err := s.EnqueueResult(PendingResult{JobID: "x"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.PendingResults()
	if len(got) != 1 || got[0].CreatedAt.IsZero() || time.Since(got[0].CreatedAt) > time.Minute {
		t.Fatalf("CreatedAt not set: %+v", got)
	}
}

func TestEnqueueResultIfAbsent(t *testing.T) {
	s := open(t)
	done := result("j", time.Now())
	if err := s.EnqueueResult(done); err != nil {
		t.Fatal(err)
	}
	failed := PendingResult{JobID: "j", Request: protocol.FinalizeRequest{Status: protocol.JobFailed, Retryable: true}}
	ok, err := s.EnqueueResultIfAbsent(failed)
	if err != nil || ok {
		t.Fatalf("must not overwrite: %v %v", ok, err)
	}
	got, _ := s.PendingResults()
	if got[0].Request.Status != protocol.JobCompleted {
		t.Fatal("COMPLETED result was overwritten")
	}
	failed.JobID = "k"
	if ok, err := s.EnqueueResultIfAbsent(failed); err != nil || !ok {
		t.Fatalf("absent case: %v %v", ok, err)
	}
}

func TestInvalidJobIDsRejected(t *testing.T) {
	s := open(t)
	for _, id := range []string{"", "../escape", "a/b", `a\b`, ".hidden", strings.Repeat("x", 129)} {
		if err := s.EnqueueResult(PendingResult{JobID: id}); err == nil {
			t.Errorf("EnqueueResult(%q) accepted", id)
		}
		if _, err := s.HasPendingResult(id); err == nil {
			t.Errorf("HasPendingResult(%q) accepted", id)
		}
		if err := s.AckResult(id); err == nil {
			t.Errorf("AckResult(%q) accepted", id)
		}
		if err := s.SetActiveJob(ActiveJob{JobID: id}); err == nil {
			t.Errorf("SetActiveJob(%q) accepted", id)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.Dir()), "escape.json")); err == nil {
		t.Fatal("path traversal wrote a file")
	}
}

func TestCorruptEntriesAreQuarantined(t *testing.T) {
	s := open(t)
	if err := s.EnqueueResult(result("good", time.Now())); err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(s.Dir(), "outbox")
	bad := map[string]string{
		"garbage.json":  "{not json",
		"empty.json":    "",
		"mismatch.json": `{"job_id":"other"}`,
	}
	for name, content := range bad {
		os.WriteFile(filepath.Join(outbox, name), []byte(content), 0o600)
	}
	os.WriteFile(filepath.Join(outbox, "README.txt"), []byte("not ours"), 0o600)

	got, err := s.PendingResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].JobID != "good" {
		t.Fatalf("got %+v", got)
	}
	for name := range bad {
		if _, err := os.Stat(filepath.Join(outbox, name+".corrupt")); err != nil {
			t.Errorf("%s not quarantined: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(outbox, name)); !os.IsNotExist(err) {
			t.Errorf("%s still in the outbox", name)
		}
	}
	if got, _ := s.PendingResults(); len(got) != 1 {
		t.Fatal("second pass changed the result")
	}
}

func TestLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	outbox := filepath.Join(dir, "outbox")
	os.MkdirAll(outbox, 0o700)
	// Leftovers from a crash before Open: removed at Open (we hold the lock).
	os.WriteFile(filepath.Join(outbox, ".x.json.tmp-123"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, ".active-job.json.tmp-9"), []byte("{"), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, p := range []string{filepath.Join(outbox, ".x.json.tmp-123"), filepath.Join(dir, ".active-job.json.tmp-9")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived Open", p)
		}
	}

	// Temp files appearing later are ignored, and deleted once over an hour old.
	fresh, old := filepath.Join(outbox, ".a.json.tmp-1"), filepath.Join(outbox, ".b.json.tmp-2")
	os.WriteFile(fresh, []byte("{"), 0o600)
	os.WriteFile(old, []byte("{"), 0o600)
	past := time.Now().Add(-2 * time.Hour)
	os.Chtimes(old, past, past)
	got, err := s.PendingResults()
	if err != nil || len(got) != 0 {
		t.Fatalf("temp files must be ignored: %+v %v", got, err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh temp file must be kept")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("old temp file must be deleted")
	}
}

func TestActiveJobMarker(t *testing.T) {
	s := open(t)
	if a, err := s.ActiveJob(); a != nil || err != nil {
		t.Fatalf("no marker: %v %v", a, err)
	}
	if err := s.ClearActiveJob(); err != nil {
		t.Fatalf("clearing a missing marker: %v", err)
	}
	want := ActiveJob{JobID: "j1", StartedAt: time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC), WorkDir: "/tmp/w/j1",
		DestDirs: []string{"/mnt/nas/out/720p"}, PID: 4242}
	if err := s.SetActiveJob(want); err != nil {
		t.Fatal(err)
	}
	want.PID = 4343 // overwrite
	if err := s.SetActiveJob(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.ActiveJob()
	if err != nil || got == nil || got.JobID != "j1" || got.PID != 4343 || !got.StartedAt.Equal(want.StartedAt) ||
		got.WorkDir != want.WorkDir || len(got.DestDirs) != 1 {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := s.ClearActiveJob(); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.ActiveJob(); a != nil {
		t.Fatal("marker survived Clear")
	}

	// Corrupt marker: reported once, moved aside, then gone.
	os.WriteFile(filepath.Join(s.Dir(), "active-job.json"), []byte("{\"job_id\": 12"), 0o600)
	if a, err := s.ActiveJob(); a != nil || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt marker: %v %v", a, err)
	}
	if a, err := s.ActiveJob(); a != nil || err != nil {
		t.Fatalf("after quarantine: %v %v", a, err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "active-job.json.corrupt")); err != nil {
		t.Fatal("corrupt marker not kept for inspection")
	}
}

func TestConcurrentUse(t *testing.T) {
	s := open(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("job-%d", i)
			for range 20 {
				_ = s.EnqueueResult(result(id, time.Now()))
				_, _ = s.PendingResults()
				_, _ = s.HasPendingResult(id)
				_ = s.SetActiveJob(ActiveJob{JobID: id})
				_, _ = s.ActiveJob()
			}
			_ = s.AckResult(id)
		}()
	}
	wg.Wait()
	if got, err := s.PendingResults(); err != nil || len(got) != 0 {
		t.Fatalf("got %d %v", len(got), err)
	}
}

func TestClosedStore(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := s.EnqueueResult(result("a", time.Now())); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
	if _, err := s.PendingResults(); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

func TestLockInProcess(t *testing.T) {
	dir := t.TempDir()
	s1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Open(dir)
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open: want ErrLocked, got %v", err)
	}
	if !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Errorf("error should name the holder: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after Close: %v", err)
	}
	s2.Close()
}

// A second process cannot take the lock while the first lives, and the lock
// is released by the OS when the holder is killed (no stale lock after a crash).
func TestLockAcrossProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a process")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), holdLockEnv+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		cmd.Process.Kill()
		t.Fatalf("child: %q %v", line, err)
	}

	_, err = Open(dir)
	if !errors.Is(err, ErrLocked) {
		cmd.Process.Kill()
		t.Fatalf("want ErrLocked while the child holds the lock, got %v", err)
	}
	if !strings.Contains(err.Error(), "pid "+strconv.Itoa(cmd.Process.Pid)) {
		t.Errorf("error should name the child's pid %d: %v", cmd.Process.Pid, err)
	}

	// Simulate a crash: SIGKILL, no chance to clean up.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("lock not released after the holder died: %v", err)
	}
	s.Close()
}
