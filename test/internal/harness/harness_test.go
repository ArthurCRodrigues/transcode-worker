package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// With HARNESS_FAKE_WORKER=1 the test binary acts as a worker: it logs its
// environment, exits 0 on SIGTERM, and exits 3 when the file named by
// HARNESS_DIE_FILE appears.
func TestMain(m *testing.M) {
	if os.Getenv("HARNESS_FAKE_WORKER") == "1" {
		fakeWorker()
		return
	}
	os.Exit(m.Run())
}

func fakeWorker() {
	fmt.Printf(`{"msg":"started","worker_id":%q,"home":%q,"token":%q}`+"\n",
		os.Getenv("WORKER_WORKER_ID"), os.Getenv("HOME"), os.Getenv("WORKER_AUTH_TOKEN"))
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	ballast := make([]byte, 8<<20) // some RSS to sample
	for i := range ballast {
		ballast[i] = byte(i)
	}
	for {
		select {
		case <-sigs:
			fmt.Println(`{"msg":"graceful shutdown"}`)
			os.Exit(0)
		case <-time.After(20 * time.Millisecond):
			if _, err := os.Stat(os.Getenv("HARNESS_DIE_FILE")); err == nil {
				fmt.Println("panic: simulated crash")
				os.Exit(3)
			}
		}
	}
}

func TestWorkerLifecycle(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_AUTH_TOKEN", "must-not-leak")
	dir := t.TempDir()
	marker := filepath.Join(dir, "unique-marker")
	die := filepath.Join(dir, "die")
	w, err := NewWorker(WorkerSpec{
		ID: "w1", Binary: self, OrchestratorURL: "http://127.0.0.1:1", NASDir: dir, Dir: filepath.Join(dir, "w1"),
		Env:  map[string]string{"HARNESS_FAKE_WORKER": "1", "HARNESS_DIE_FILE": die},
		Args: []string{"run", "--marker=" + marker},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop(5 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !w.Running() || w.PID() == 0 {
		t.Fatal("not running")
	}
	time.Sleep(200 * time.Millisecond)
	if rss, err := w.SampleRSS(); err != nil || rss == 0 {
		t.Fatalf("rss %d: %v", rss, err)
	}
	ps, err := FindProcesses([]string{marker})
	if err != nil || len(ps) != 1 || int(ps[0].PID) != w.PID() {
		t.Fatalf("FindProcesses: %+v %v", ps, err)
	}
	home, _ := json.Marshal(w.HomeDir) // the log is JSON: Windows backslashes are escaped
	if !w.LogContains(`"worker_id":"w1"`) || w.LogContains("must-not-leak") || !w.LogContains(string(home)) {
		t.Fatalf("environment not isolated:\n%s", w.LogTail(5))
	}

	if CanTerminate {
		if err := w.Terminate(); err != nil {
			t.Fatal(err)
		}
		e, err := w.Wait(ctx)
		if err != nil || e.Code != 0 || !e.Expected {
			t.Fatalf("graceful exit: %+v %v", e, err)
		}
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
	}

	if err := w.Kill(); err != nil {
		t.Fatal(err)
	}
	if e, err := w.Wait(ctx); err != nil || !e.Expected || e.Code == 0 {
		t.Fatalf("kill: %+v %v", e, err)
	}
	if len(w.UnexpectedExits()) != 0 {
		t.Fatal("harness-caused exits must be expected")
	}

	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(die, nil, 0o644)
	e, err := w.Wait(ctx)
	if err != nil || e.Code != 3 || e.Expected {
		t.Fatalf("crash: %+v %v", e, err)
	}
	if u := w.UnexpectedExits(); len(u) != 1 {
		t.Fatalf("unexpected exits: %+v", u)
	}
	if got := w.ScanLog("panic:"); len(got) != 1 {
		t.Fatalf("ScanLog: %v", got)
	}
	if !strings.Contains(w.LogTail(3), `"harness":"exit"`) {
		t.Fatalf("log tail: %s", w.LogTail(3))
	}
	wantStarts := 2
	if CanTerminate {
		wantStarts = 3
	}
	if w.Starts() != wantStarts {
		t.Fatalf("starts = %d", w.Starts())
	}
}

func TestScratchAndOutboxChecks(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "temp", "job-1"), 0o755)
	os.MkdirAll(filepath.Join(dir, "temp", "unrelated"), 0o755)
	got, err := ScratchLeftovers(filepath.Join(dir, "temp"), []string{"job-1", "job-2"})
	if err != nil || len(got) != 1 || filepath.Base(got[0]) != "job-1" {
		t.Fatalf("ScratchLeftovers: %v %v", got, err)
	}
	os.MkdirAll(filepath.Join(dir, "state", "outbox"), 0o755)
	os.WriteFile(filepath.Join(dir, "state", "outbox", "job-1.json"), []byte("{}"), 0o644)
	if got, _ := OutboxEntries(filepath.Join(dir, "state")); len(got) != 1 {
		t.Fatalf("OutboxEntries: %v", got)
	}
}
