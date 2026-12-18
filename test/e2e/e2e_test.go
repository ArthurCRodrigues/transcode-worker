//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/testutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
	"github.com/ArthurCRodrigues/transcode-worker/test/internal/harness"
)

var (
	workerBin string // built once in TestMain
	tmpRoot   string

	clipsOnce sync.Once
	clipsDir  string
	clips     []harness.Clip
	clipsOK   bool
)

func TestMain(m *testing.M) {
	if reason := harness.RequireFFmpegMain(); reason != "" {
		fmt.Println("skipping e2e tests:", reason)
		os.Exit(0)
	}
	var err error
	if tmpRoot, err = os.MkdirTemp("", "transcode-e2e-"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if workerBin, err = harness.BuildWorker(tmpRoot, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if code == 0 {
		os.RemoveAll(tmpRoot)
	} else {
		fmt.Println("e2e artifacts kept in", tmpRoot)
	}
	os.Exit(code)
}

// sampleClips generates the shared source clips once.
func sampleClips(t *testing.T) (string, []harness.Clip) {
	t.Helper()
	clipsOnce.Do(func() {
		clipsDir = filepath.Join(tmpRoot, "clips")
		clips = harness.GenerateClips(t, clipsDir,
			testutil.ClipOptions{Name: "holiday.mkv", Seconds: 3, Width: 640, Height: 360, Audio: true},
			testutil.ClipOptions{Name: "subs.mkv", Seconds: 2, Audio: true, Subtitles: true},
			testutil.ClipOptions{Name: "silent.mp4", Seconds: 2},
			testutil.ClipOptions{Name: "tenbit.mkv", Seconds: 2, Audio: true, TenBit: true},
		)
		clipsOK = true
	})
	if !clipsOK {
		t.Fatal("clip generation failed in an earlier test")
	}
	return clipsDir, clips
}

func heightOf(cs []harness.Clip) func(string) int {
	return func(src string) int {
		for _, c := range cs {
			if c.Rel == src {
				return c.Height
			}
		}
		return 0
	}
}

func ctxT(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func newCluster(t *testing.T, workers int, orch fakeorch.Options) (*harness.Cluster, []harness.Clip) {
	t.Helper()
	dir, cs := sampleClips(t)
	orch.StrictHeaders = true
	if orch.LeaseTimeout == 0 {
		orch.LeaseTimeout = 10 * time.Second
	}
	c := harness.StartCluster(t, harness.ClusterOptions{
		Workers:      workers,
		WorkerBinary: workerBin,
		Root:         t.TempDir(),
		NASTemplate:  dir,
		IDPrefix:     "e2e-w",
		Orch:         orch,
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(c.Diagnostics())
		}
	})
	return c, cs
}

// cliEnv is a worker-like environment for one-shot commands.
func cliEnv(t *testing.T, orchURL, nas string) []string {
	t.Helper()
	w, err := harness.NewWorker(harness.WorkerSpec{ID: "e2e-cli", Binary: workerBin, OrchestratorURL: orchURL, NASDir: nas, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return w.Environ()
}

func TestVersion(t *testing.T) {
	res := harness.RunCLI(ctxT(t, 30*time.Second), workerBin, os.Environ(), "version")
	if res.Code != 0 || !strings.Contains(res.Stdout+res.Stderr, "transcode-worker") {
		t.Fatalf("version: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
}

func TestUnknownCommandIsAUsageError(t *testing.T) {
	res := harness.RunCLI(ctxT(t, 30*time.Second), workerBin, os.Environ(), "definitely-not-a-command")
	if res.Code != 2 {
		t.Fatalf("exit %d, want 2 (usage error)\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
}

func TestProbeJSON(t *testing.T) {
	nas := t.TempDir()
	res := harness.RunCLI(ctxT(t, 90*time.Second), workerBin, cliEnv(t, "http://127.0.0.1:9", nas), "probe", "--json")
	if res.Code != 0 {
		t.Fatalf("probe --json: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	out := strings.TrimSpace(res.Stdout)
	if !json.Valid([]byte(out)) {
		t.Fatalf("probe --json stdout is not (only) JSON:\n%s", out)
	}
	if !strings.Contains(out, "libx264") {
		t.Fatalf("probe output does not list libx264:\n%s", out)
	}
}

func TestCheck(t *testing.T) {
	orch := fakeorch.New(fakeorch.Options{})
	t.Cleanup(orch.Close)
	hs := httptest.NewServer(orch)
	t.Cleanup(hs.Close)
	nas := t.TempDir()

	t.Run("healthy", func(t *testing.T) {
		res := harness.RunCLI(ctxT(t, 90*time.Second), workerBin, cliEnv(t, hs.URL, nas), "check")
		if res.Code != 0 {
			t.Fatalf("check on a healthy setup: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	t.Run("missing NAS", func(t *testing.T) {
		missing := filepath.Join(nas, "not-mounted")
		res := harness.RunCLI(ctxT(t, 90*time.Second), workerBin, cliEnv(t, hs.URL, missing), "check")
		if res.Code == 0 {
			t.Fatalf("check must fail when the NAS path is missing\nstdout: %s\nstderr: %s", res.Stdout, res.Stderr)
		}
		if !strings.Contains(strings.ToLower(res.Stdout+res.Stderr), "nas") {
			t.Errorf("check output should mention the NAS problem:\n%s%s", res.Stdout, res.Stderr)
		}
	})
	t.Run("orchestrator down", func(t *testing.T) {
		res := harness.RunCLI(ctxT(t, 90*time.Second), workerBin, cliEnv(t, "http://127.0.0.1:9", nas), "check")
		if res.Code == 0 {
			t.Fatalf("check must fail when the orchestrator is unreachable\nstdout: %s\nstderr: %s", res.Stdout, res.Stderr)
		}
	})
}

func TestHappyPathTwoWorkers(t *testing.T) {
	c, cs := newCluster(t, 2, fakeorch.Options{})
	ctx := ctxT(t, 3*time.Minute)
	if err := c.WaitRegistered(ctx); err != nil {
		t.Fatal(err)
	}
	for i, cl := range cs {
		id := fmt.Sprintf("happy-%d", i+1)
		if _, err := c.Orch.Enqueue(harness.JobSpec(id, cl.Rel, []string{"360p", "240p"}, 1)); err != nil {
			t.Fatal(err)
		}
	}
	st, err := c.WaitAllTerminal(ctx)
	if err != nil {
		t.Fatalf("jobs did not finish: %v", err)
	}
	for _, j := range st.Jobs {
		if j.State != fakeorch.JobCompleted {
			t.Errorf("job %s ended %s: %s", j.ID, j.State, j.ErrorMsg)
		}
		if j.Assignments != 1 {
			t.Errorf("job %s needed %d assignments without any fault injected", j.ID, j.Assignments)
		}
		if r := j.Result; r != nil && (len(r.Renditions) != 2 || r.Metrics.TotalTimeMS <= 0) {
			t.Errorf("job %s: incomplete result %+v", j.ID, r)
		}
	}
	for _, p := range c.VerifyOutputs(st, true, heightOf(cs)) {
		t.Error(p)
	}
	// Audio is carried when the source has it; subtitles never break HLS.
	for _, j := range st.Jobs {
		seg := filepath.Join(c.NAS, "processed", j.ID, "240p")
		entries, _ := filepath.Glob(filepath.Join(seg, "*.ts"))
		if len(entries) == 0 {
			continue
		}
		want := !strings.Contains(j.Spec.Input.SourceURL, "silent")
		if got := harness.HasAudio(entries[0]); got != want {
			t.Errorf("job %s (%s): audio in segment = %v, want %v", j.ID, j.Spec.Input.SourceURL, got, want)
		}
	}
	if len(st.Violations) > 0 {
		t.Errorf("protocol violations: %+v", st.Violations)
	}
	for _, w := range st.Workers {
		if !slices.Contains(w.Info.Encoders, "libx264") || w.Info.OS != runtime.GOOS || w.Info.Version == "" {
			t.Errorf("worker %s registered incomplete info: %+v", w.ID, w.Info)
		}
	}
	if left, _ := fakeorch.FindLeftovers(c.NAS); len(left) > 0 {
		t.Errorf("partial outputs left on the NAS: %v", left)
	}
	ids := make([]string, 0, len(st.Jobs))
	for _, j := range st.Jobs {
		ids = append(ids, j.ID)
	}
	time.Sleep(2 * time.Second) // let the last outbox flush and scratch cleanup settle
	for _, w := range c.Workers {
		if left, _ := harness.ScratchLeftovers(w.TempDir, ids); len(left) > 0 {
			t.Errorf("%s left scratch dirs: %v", w.Spec.ID, left)
		}
		if ob, _ := harness.OutboxEntries(w.StateDir); len(ob) > 0 {
			t.Errorf("%s has undelivered results: %v", w.Spec.ID, ob)
		}
	}
}

func TestInvalidJobsFailPermanently(t *testing.T) {
	c, cs := newCluster(t, 1, fakeorch.Options{})
	ctx := ctxT(t, 2*time.Minute)
	if err := c.WaitRegistered(ctx); err != nil {
		t.Fatal(err)
	}
	escape := harness.JobSpec("escape", "../../etc/passwd", []string{"240p"}, 1)
	missing := harness.JobSpec("missing", "movies/does-not-exist.mkv", []string{"240p"}, 1)
	badRes := harness.JobSpec("bad-res", cs[0].Rel, []string{"240p"}, 1)
	badRes.Outputs[0].Resolution = "999p"
	outside := harness.JobSpec("outside", cs[0].Rel, []string{"240p"}, 1)
	outside.Outputs[0].DestPath = "../outside-the-nas"
	outside.OutputBase = "../"
	for _, j := range []protocol.Job{escape, missing, badRes, outside} {
		if _, err := c.Orch.Enqueue(j); err != nil {
			t.Fatal(err)
		}
	}
	st, err := c.WaitAllTerminal(ctx)
	if err != nil {
		t.Fatalf("invalid jobs did not settle: %v", err)
	}
	for _, j := range st.Jobs {
		if j.State != fakeorch.JobFailed || j.Assignments != 1 || j.Result == nil || j.Result.Retryable {
			t.Errorf("job %s: state %s after %d assignments (retryable=%v); want failed, non-retryable, first attempt",
				j.ID, j.State, j.Assignments, j.Result != nil && j.Result.Retryable)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(c.NAS), "outside-the-nas")); err == nil {
		t.Error("a job wrote outside the NAS root")
	}
}

func TestInitThenRunWithConfig(t *testing.T) {
	_, cs := sampleClips(t)
	c, _ := newCluster(t, 0, fakeorch.Options{})
	cfg := filepath.Join(t.TempDir(), "conf", "worker.yml")
	env := cliEnv(t, c.URL, c.NAS)
	res := harness.RunCLI(ctxT(t, 30*time.Second), workerBin, env,
		"init", "--orchestrator", c.URL, "--nas", c.NAS, "--worker-id", "e2e-from-config", "--config", cfg)
	if res.Code != 0 {
		t.Fatalf("init: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("init did not write %s: %v", cfg, err)
	}
	if !strings.Contains(string(data), c.URL) || !strings.Contains(string(data), "e2e-from-config") {
		t.Fatalf("config lacks the given settings:\n%s", data)
	}
	if res := harness.RunCLI(ctxT(t, 30*time.Second), workerBin, env,
		"init", "--orchestrator", c.URL, "--nas", c.NAS, "--config", cfg); res.Code == 0 {
		t.Error("init must refuse to overwrite an existing config without --force")
	}

	// Run with ONLY the config file for the essentials (no orchestrator, NAS,
	// id, state or temp env vars); tuning knobs stay in env to keep it fast.
	w, err := harness.NewWorker(harness.WorkerSpec{
		ID: "e2e-from-config", Binary: workerBin, Dir: filepath.Join(c.Root, "from-config"),
		Args:  []string{"run", "--config", cfg},
		Unset: []string{"WORKER_CONFIG", "WORKER_ORCHESTRATOR_URL", "WORKER_NAS_MOUNT_PATH", "WORKER_WORKER_ID", "WORKER_STATE_DIR", "WORKER_TEMP_DIR"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Workers = append(c.Workers, w)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t, 2*time.Minute)
	if _, err := c.Orch.Enqueue(harness.JobSpec("from-config", cs[0].Rel, []string{"240p"}, 1)); err != nil {
		t.Fatal(err)
	}
	st, err := c.WaitAllTerminal(ctx)
	if err != nil || st.Job("from-config").State != fakeorch.JobCompleted {
		t.Fatalf("worker configured by file did not complete the job: %v", err)
	}
	if st.Job("from-config").WorkerID != "e2e-from-config" {
		t.Fatalf("job done by %q", st.Job("from-config").WorkerID)
	}
	if harness.CanTerminate {
		stopGracefully(t, w)
	}
}

func stopGracefully(t *testing.T, w *harness.Worker) {
	t.Helper()
	start := time.Now()
	if err := w.Terminate(); err != nil {
		t.Fatal(err)
	}
	e, err := w.Wait(ctxT(t, 20*time.Second))
	if err != nil {
		t.Fatalf("worker did not exit within 20s of SIGTERM\n%s", w.LogTail(30))
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("graceful shutdown took %v (limit 15s)", d)
	}
	if e.Code != 0 {
		t.Errorf("exit code %d after SIGTERM, want 0\n%s", e.Code, w.LogTail(30))
	}
}

func TestSIGTERMExitsCleanly(t *testing.T) {
	if !harness.CanTerminate {
		t.Skip("no SIGTERM on this OS")
	}
	c, _ := newCluster(t, 1, fakeorch.Options{})
	if err := c.WaitRegistered(ctxT(t, time.Minute)); err != nil {
		t.Fatal(err)
	}
	stopGracefully(t, c.Workers[0])
}

func TestAuthToken(t *testing.T) {
	_, cs := sampleClips(t)
	c, _ := newCluster(t, 0, fakeorch.Options{AuthToken: "family-secret"})
	mk := func(id, token string) *harness.Worker {
		w, err := harness.NewWorker(harness.WorkerSpec{ID: id, Binary: workerBin, OrchestratorURL: c.URL, NASDir: c.NAS,
			Dir: filepath.Join(c.Root, id), Env: map[string]string{"WORKER_AUTH_TOKEN": token}})
		if err != nil {
			t.Fatal(err)
		}
		c.Workers = append(c.Workers, w)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		return w
	}
	good := mk("e2e-good-token", "family-secret")
	bad := mk("e2e-bad-token", "guess")
	ctx := ctxT(t, 2*time.Minute)
	if _, err := c.Orch.Enqueue(harness.JobSpec("auth", cs[0].Rel, []string{"240p"}, 1)); err != nil {
		t.Fatal(err)
	}
	st, err := c.WaitAllTerminal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j := st.Job("auth"); j.State != fakeorch.JobCompleted || j.WorkerID != good.Spec.ID {
		t.Fatalf("job: %+v", j)
	}
	if st.Worker(bad.Spec.ID) != nil {
		t.Fatal("worker with a wrong token got registered")
	}
	if st.Counters.Unauthorized == 0 {
		t.Fatal("wrong token never hit the orchestrator")
	}
	if !bad.Running() {
		t.Fatalf("a wrong token must not crash the worker (it retries slowly)\n%s", bad.LogTail(20))
	}
}

func TestWorkerStartedBeforeOrchestrator(t *testing.T) {
	_, cs := sampleClips(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens yet: the NAS is still booting

	dir, _ := sampleClips(t)
	root := t.TempDir()
	nas := filepath.Join(root, "nas")
	if err := harness.CopyDir(dir, nas); err != nil {
		t.Fatal(err)
	}
	w, err := harness.NewWorker(harness.WorkerSpec{ID: "e2e-early", Binary: workerBin, OrchestratorURL: "http://" + addr, NASDir: nas, Dir: filepath.Join(root, "w")})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Stop(20 * time.Second) })
	time.Sleep(3 * time.Second)
	if !w.Running() {
		t.Fatalf("worker must keep retrying while the orchestrator is down\n%s", w.LogTail(20))
	}

	orch := fakeorch.New(fakeorch.Options{NASRoot: nas, StrictHeaders: true})
	t.Cleanup(orch.Close)
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("port %s was taken meanwhile: %v", addr, err)
	}
	hs := &http.Server{Handler: orch}
	go hs.Serve(ln2)
	t.Cleanup(func() { hs.Close() })
	if _, err := orch.Enqueue(harness.JobSpec("late-orch", cs[0].Rel, []string{"240p"}, 1)); err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t, 2*time.Minute) // registration backoff is capped, so this is generous
	if _, err := orch.WaitFor(ctx, func(st fakeorch.State) bool {
		j := st.Job("late-orch")
		return j != nil && j.State == fakeorch.JobCompleted
	}); err != nil {
		t.Fatalf("worker never recovered once the orchestrator came up\n%s", w.LogTail(30))
	}
}
