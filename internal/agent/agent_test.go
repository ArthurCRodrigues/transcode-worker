package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"sort"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/media"
	"github.com/ArthurCRodrigues/transcode-worker/internal/orchestrator"
	"github.com/ArthurCRodrigues/transcode-worker/internal/store"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// These tests run inside synctest bubbles: time is fake and advances only
// when every goroutine is blocked, so minutes of backoff run instantly and
// deterministically.

// ===== fakes =====

var errNetwork = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

type call struct {
	kind  string // register | sync | update | finalize
	jobID string
	sync  protocol.SyncRequest
	resp  *protocol.SyncResponse
	reg   protocol.RegisterRequest
	upd   protocol.JobUpdateRequest
	fin   protocol.FinalizeRequest
	err   error
}

type fakeOrch struct {
	mu         sync.Mutex
	calls      []call
	registered bool
	queue      []*protocol.Job
	regResp    *protocol.RegisterResponse
	// Optional fault hooks; n counts calls of that kind (1-based).
	registerErr func(n int) error
	syncHook    func(req protocol.SyncRequest) (resp *protocol.SyncResponse, handled bool)
	updateErr   func(jobID string) error
	finalizeErr func(jobID string, n int) error
	nReg, nFin  int
}

func (f *fakeOrch) Register(_ context.Context, req protocol.RegisterRequest) (*protocol.RegisterResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nReg++
	var err error
	if f.registerErr != nil {
		err = f.registerErr(f.nReg)
	}
	f.calls = append(f.calls, call{kind: "register", reg: req, err: err})
	if err != nil {
		return nil, err
	}
	f.registered = true
	return f.regResp, nil
}

func (f *fakeOrch) Sync(_ context.Context, req protocol.SyncRequest) (*protocol.SyncResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.syncHook != nil {
		if resp, handled := f.syncHook(req); handled {
			f.calls = append(f.calls, call{kind: "sync", sync: req, resp: resp})
			return resp, nil
		}
	}
	if !f.registered {
		err := &orchestrator.StatusError{Op: "sync", Code: 404}
		f.calls = append(f.calls, call{kind: "sync", sync: req, err: err})
		return nil, err
	}
	resp := &protocol.SyncResponse{Ack: true}
	if req.Status == protocol.StatusIdle && len(f.queue) > 0 {
		resp.AssignedJob, f.queue = f.queue[0], f.queue[1:]
	}
	f.calls = append(f.calls, call{kind: "sync", sync: req, resp: resp})
	return resp, nil
}

func (f *fakeOrch) UpdateJob(_ context.Context, jobID string, req protocol.JobUpdateRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var err error
	if f.updateErr != nil {
		err = f.updateErr(jobID)
	}
	f.calls = append(f.calls, call{kind: "update", jobID: jobID, upd: req, err: err})
	return err
}

func (f *fakeOrch) Finalize(_ context.Context, jobID string, req protocol.FinalizeRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nFin++
	var err error
	if f.finalizeErr != nil {
		err = f.finalizeErr(jobID, f.nFin)
	}
	f.calls = append(f.calls, call{kind: "finalize", jobID: jobID, fin: req, err: err})
	return err
}

func (f *fakeOrch) enqueue(j *protocol.Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, j)
}

func (f *fakeOrch) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registered = false
}

func (f *fakeOrch) snapshot() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeOrch) count(kind string) int {
	n := 0
	for _, c := range f.snapshot() {
		if c.kind == kind {
			n++
		}
	}
	return n
}

// delivered returns the successfully delivered finalize for jobID, if any.
func (f *fakeOrch) delivered(jobID string) (protocol.FinalizeRequest, bool) {
	for _, c := range f.snapshot() {
		if c.kind == "finalize" && c.jobID == jobID && c.err == nil {
			return c.fin, true
		}
	}
	return protocol.FinalizeRequest{}, false
}

func (f *fakeOrch) lastSync() protocol.SyncRequest {
	calls := f.snapshot()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].kind == "sync" {
			return calls[i].sync
		}
	}
	return protocol.SyncRequest{}
}

type memStore struct {
	mu      sync.Mutex
	pending map[string]store.PendingResult
	active  *store.ActiveJob
}

func newMemStore() *memStore { return &memStore{pending: map[string]store.PendingResult{}} }

func (s *memStore) EnqueueResult(r store.PendingResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.pending[r.JobID]; ok && !old.CreatedAt.IsZero() && r.CreatedAt.IsZero() {
		r.CreatedAt = old.CreatedAt
	}
	s.pending[r.JobID] = r
	return nil
}

func (s *memStore) PendingResults() ([]store.PendingResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.PendingResult, 0, len(s.pending))
	for _, r := range s.pending {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].JobID < out[j].JobID
	})
	return out, nil
}

func (s *memStore) HasPendingResult(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.pending[id]
	return ok, nil
}

func (s *memStore) AckResult(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, id)
	return nil
}

func (s *memStore) SetActiveJob(a store.ActiveJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = &a
	return nil
}

func (s *memStore) ActiveJob() (*store.ActiveJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil, nil
	}
	a := *s.active
	return &a, nil
}

func (s *memStore) ClearActiveJob() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = nil
	return nil
}

func (s *memStore) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

type fakeTranscoder struct {
	mu       sync.Mutex
	runs     []string
	duration time.Duration // simulated encode time
	block    chan struct{} // when set, Run waits for it (or ctx)
	err      error
	ctxErr   error // ctx error observed by the last run
}

func (f *fakeTranscoder) Run(ctx context.Context, rj *media.ResolvedJob, h media.Hooks) (*media.Result, error) {
	f.mu.Lock()
	f.runs = append(f.runs, rj.Job.JobID)
	block, dur, err := f.block, f.duration, f.err
	f.mu.Unlock()
	if h.OnProcessStart != nil {
		h.OnProcessStart(4242)
	}
	if h.OnProgress != nil {
		h.OnProgress(media.Progress{Percent: 42, FPS: 50, Speed: 2})
	}
	wait := time.After(dur)
	if block != nil {
		wait = nil
	}
	select {
	case <-block:
	case <-wait:
	case <-ctx.Done():
		f.mu.Lock()
		f.ctxErr = ctx.Err()
		f.mu.Unlock()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return &media.Result{ManifestURL: "/processed/" + rj.Job.JobID + "/master.m3u8", OutputBytes: 1234}, nil
}

func (f *fakeTranscoder) WorkDir(id string) string { return "/scratch/" + id }

func (f *fakeTranscoder) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

// ===== harness =====

type harness struct {
	t       *testing.T
	orch    *fakeOrch
	st      *memStore
	tr      *fakeTranscoder
	env     Env
	set     Settings
	cancel  context.CancelFunc
	done    chan struct{}
	capsErr func(n int) error
	nasErr  error
	mu      sync.Mutex
	nCaps   int
	killed  []int
	cleaned []string
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, orch: &fakeOrch{}, st: newMemStore(), tr: &fakeTranscoder{duration: 3 * time.Second}}
	h.env = Env{
		Client: h.orch,
		Store:  h.st,
		DetectCapabilities: func(context.Context) (*media.Capabilities, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.nCaps++
			if h.capsErr != nil {
				if err := h.capsErr(h.nCaps); err != nil {
					return nil, err
				}
			}
			return &media.Capabilities{FFmpegVersion: "8.1", Encoders: []string{"libx264"}, Tags: []string{"h264", "libx264"}}, nil
		},
		NewTranscoder: func(*media.Capabilities) Transcoder { return h.tr },
		Resolve: func(job *protocol.Job) (*media.ResolvedJob, error) {
			if job.Input.SourceURL == "" {
				return nil, &media.JobError{Msg: "job has no input"}
			}
			return &media.ResolvedJob{Job: job}, nil
		},
		SampleStats: func(context.Context) (protocol.HardwareStats, error) {
			return protocol.HardwareStats{CPUPercent: 3, RAMPercent: 40}, nil
		},
		CheckNAS: func(context.Context, bool) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.nasErr
		},
		KillOrphan: func(pid int, marker string) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.killed = append(h.killed, pid)
			return true, nil
		},
		RemoveLeftovers: func(dirs []string, jobID string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.cleaned = append(h.cleaned, jobID)
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.set = Settings{WorkerID: "test-pc", SyncInterval: time.Second, ProgressInterval: time.Second}
	return h
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan struct{})
	a := New(h.env, h.set)
	go func() {
		defer close(h.done)
		_ = a.Run(ctx)
	}()
}

func (h *harness) stop() {
	h.cancel()
	<-h.done
}

func job(id string) *protocol.Job {
	return &protocol.Job{JobID: id, Input: protocol.Input{SourceURL: "movies/" + id + ".mkv"},
		Outputs: []protocol.Output{{Resolution: "720p", Bitrate: "2500k", Codec: "h264", DestPath: "processed/" + id + "/720p"}}}
}

// eventually polls cond while letting fake time advance.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ===== tests =====

func TestHappyPathDeliversResultBeforeReportingIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		j := job("job-1")
		j.AttemptID = "job-1#1"
		h.orch.enqueue(j)
		h.start()
		eventually(t, "job-1 delivered", func() bool { _, ok := h.orch.delivered("job-1"); return ok })
		eventually(t, "an idle sync after delivery", func() bool { return h.orch.lastSync().Status == protocol.StatusIdle })
		h.stop()

		fin, _ := h.orch.delivered("job-1")
		if fin.Status != protocol.JobCompleted || fin.ManifestURL != "/processed/job-1/master.m3u8" || fin.WorkerID != "test-pc" || fin.AttemptID != "job-1#1" {
			t.Fatalf("unexpected result: %+v", fin)
		}
		calls := h.orch.snapshot()
		if calls[0].kind != "register" {
			t.Fatalf("first call should be register, got %s", calls[0].kind)
		}
		// Between assignment and delivery, every sync must report the job as ours.
		assigned, delivered := -1, -1
		for i, c := range calls {
			if c.kind == "sync" && c.resp != nil && c.resp.AssignedJob != nil && assigned < 0 {
				assigned = i
			}
			if c.kind == "finalize" && c.err == nil && delivered < 0 {
				delivered = i
			}
		}
		if assigned < 0 || delivered < assigned {
			t.Fatalf("assignment/delivery order wrong: %d %d", assigned, delivered)
		}
		for _, c := range calls[assigned+1 : delivered] {
			if c.kind == "sync" && (c.sync.Status != protocol.StatusBusy || c.sync.CurrentJobID != "job-1") {
				t.Fatalf("sync during the job reported %+v", c.sync)
			}
		}
		for _, c := range calls {
			if c.kind == "update" && c.upd.AttemptID != "job-1#1" {
				t.Fatalf("progress update without attempt id: %+v", c.upd)
			}
		}
		if h.orch.count("update") == 0 {
			t.Fatal("expected progress updates")
		}
		if a, _ := h.st.ActiveJob(); a != nil || h.st.pendingCount() != 0 {
			t.Fatalf("state not clean: marker=%v pending=%d", a, h.st.pendingCount())
		}
	})
}

func TestKeepsRetryingWhenOrchestratorIsDownAtStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.orch.registerErr = func(n int) error {
			if n <= 8 {
				return errNetwork
			}
			return nil
		}
		start := time.Now()
		h.start()
		eventually(t, "registration", func() bool { return h.orch.count("sync") > 0 })
		h.stop()
		if got := h.orch.count("register"); got != 9 {
			t.Fatalf("register attempts = %d, want 9", got)
		}
		// Backoff is capped (30s) so recovery happens within minutes, not hours.
		if took := time.Since(start); took > 4*time.Minute {
			t.Fatalf("took %v to recover", took)
		}
	})
}

func TestReRegistersAfterOrchestratorRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.start()
		eventually(t, "first sync", func() bool { return h.orch.count("sync") >= 2 })
		h.orch.forget()
		eventually(t, "re-registration", func() bool { return h.orch.count("register") == 2 })
		eventually(t, "syncing again", func() bool {
			c := h.orch.snapshot()
			return c[len(c)-1].kind == "sync" && c[len(c)-1].err == nil
		})
		h.stop()
	})
}

func TestUndeliveredResultIsRetriedAndKeepsTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.orch.finalizeErr = func(_ string, n int) error {
			if n <= 4 {
				return &orchestrator.StatusError{Op: "finalize", Code: 503}
			}
			return nil
		}
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "a failed delivery", func() bool { return h.orch.nFinSafe() >= 1 })
		// While the result is undelivered the worker must still claim the job.
		eventually(t, "a sync while undelivered", func() bool {
			s := h.orch.lastSync()
			return s.CurrentJobID == "job-1" && s.CurrentJobProgress == 100
		})
		if s := h.orch.lastSync(); s.Status != protocol.StatusBusy {
			t.Fatalf("worker reported %s with an undelivered result", s.Status)
		}
		eventually(t, "delivery", func() bool { _, ok := h.orch.delivered("job-1"); return ok })
		eventually(t, "idle", func() bool { return h.orch.lastSync().Status == protocol.StatusIdle })
		h.stop()
		if h.tr.runCount() != 1 {
			t.Fatalf("transcoded %d times", h.tr.runCount())
		}
	})
}

func (f *fakeOrch) nFinSafe() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nFin
}

func TestPermanentlyRejectedResultIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.orch.finalizeErr = func(string, int) error { return &orchestrator.StatusError{Op: "finalize", Code: 409} }
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "rejection", func() bool { return h.orch.nFinSafe() == 1 })
		eventually(t, "idle", func() bool { return h.orch.lastSync().Status == protocol.StatusIdle })
		time.Sleep(time.Minute)
		h.stop()
		if n := h.orch.nFinSafe(); n != 1 {
			t.Fatalf("a permanently rejected result was retried (%d attempts)", n)
		}
		if h.st.pendingCount() != 0 {
			t.Fatal("rejected result still queued")
		}
	})
}

func TestFailureClassification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.err = &media.JobError{Retryable: false, Msg: "input file does not exist"}
		h.orch.enqueue(job("job-1"))
		bad := job("job-2")
		bad.Input.SourceURL = "" // rejected by Resolve
		h.orch.enqueue(bad)
		h.start()
		eventually(t, "both results", func() bool {
			_, a := h.orch.delivered("job-1")
			_, b := h.orch.delivered("job-2")
			return a && b
		})
		h.stop()
		for _, id := range []string{"job-1", "job-2"} {
			fin, _ := h.orch.delivered(id)
			if fin.Status != protocol.JobFailed || fin.Retryable || fin.ErrorMsg == "" {
				t.Fatalf("%s: %+v", id, fin)
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !slices.Contains(h.cleaned, "job-1") {
			t.Fatal("NAS leftovers not cleaned after a failed job")
		}
	})
}

func TestOrchestratorCanCancelTheRunningJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.block = make(chan struct{})
		h.orch.enqueue(job("job-1"))
		h.orch.syncHook = func(req protocol.SyncRequest) (*protocol.SyncResponse, bool) {
			if req.CurrentJobID == "job-1" {
				return &protocol.SyncResponse{Ack: true, CancelJobID: "job-1"}, true
			}
			return nil, false
		}
		h.start()
		eventually(t, "transcode cancelled", func() bool {
			h.tr.mu.Lock()
			defer h.tr.mu.Unlock()
			return h.tr.ctxErr != nil
		})
		n := h.orch.count("sync")
		eventually(t, "idle after cancel", func() bool {
			return h.orch.count("sync") > n && h.orch.lastSync().Status == protocol.StatusIdle
		})
		h.stop()
		if _, ok := h.orch.delivered("job-1"); ok || h.orch.count("finalize") != 0 {
			t.Fatal("a cancelled job must not be finalized")
		}
	})
}

func TestProgressConflictAbortsJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.block = make(chan struct{})
		h.orch.updateErr = func(string) error { return &orchestrator.StatusError{Op: "update", Code: 409} }
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "abort", func() bool {
			h.tr.mu.Lock()
			defer h.tr.mu.Unlock()
			return h.tr.ctxErr != nil
		})
		eventually(t, "idle", func() bool { return h.orch.lastSync().Status == protocol.StatusIdle })
		h.stop()
		if h.orch.count("finalize") != 0 {
			t.Fatal("a reassigned job must not be finalized")
		}
	})
}

func TestGracefulShutdownReportsInterruptedJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.block = make(chan struct{})
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "job running", func() bool { return h.tr.runCount() == 1 })
		start := time.Now()
		h.stop()
		if took := time.Since(start); took > 15*time.Second {
			t.Fatalf("shutdown took %v", took)
		}
		fin, ok := h.orch.delivered("job-1")
		if !ok || fin.Status != protocol.JobFailed || !fin.Retryable {
			t.Fatalf("interrupted job should be reported FAILED+retryable, got %+v (delivered=%v)", fin, ok)
		}
		if last := h.orch.lastSync(); last.StatusReason != protocol.ReasonShuttingDown {
			t.Fatalf("final sync should announce shutdown, got %+v", last)
		}
		if a, _ := h.st.ActiveJob(); a != nil {
			t.Fatal("marker left behind after a graceful shutdown")
		}
	})
}

func TestShutdownWhileOrchestratorDownKeepsResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.block = make(chan struct{})
		var down bool
		var mu sync.Mutex
		h.orch.finalizeErr = func(string, int) error {
			mu.Lock()
			defer mu.Unlock()
			if down {
				return errNetwork
			}
			return nil
		}
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "job running", func() bool { return h.tr.runCount() == 1 })
		mu.Lock()
		down = true
		mu.Unlock()
		h.stop()
		if h.st.pendingCount() != 1 {
			t.Fatalf("result must stay in the outbox for the next start, pending=%d", h.st.pendingCount())
		}
	})
}

func TestCrashRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		_ = h.st.SetActiveJob(store.ActiveJob{JobID: "job-9", StartedAt: time.Now().Add(-time.Hour), WorkDir: "/scratch/job-9", PID: 777, DestDirs: []string{"/nas/out/720p"}})
		h.start()
		eventually(t, "recovery result delivered", func() bool { _, ok := h.orch.delivered("job-9"); return ok })
		h.stop()
		fin, _ := h.orch.delivered("job-9")
		if fin.Status != protocol.JobFailed || !fin.Retryable {
			t.Fatalf("crashed job should be FAILED+retryable: %+v", fin)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !slices.Equal(h.killed, []int{777}) || !slices.Contains(h.cleaned, "job-9") {
			t.Fatalf("orphan not reaped / leftovers not cleaned: killed=%v cleaned=%v", h.killed, h.cleaned)
		}
		if a, _ := h.st.ActiveJob(); a != nil {
			t.Fatal("marker not cleared")
		}
	})
}

func TestCrashRecoveryKeepsAlreadyQueuedResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		// Crash between "result queued" and "marker cleared": the COMPLETED
		// result must win over the generic "worker restarted" failure.
		_ = h.st.EnqueueResult(store.PendingResult{JobID: "job-9", CreatedAt: time.Now(),
			Request: protocol.FinalizeRequest{WorkerID: "test-pc", Status: protocol.JobCompleted, ManifestURL: "/m.m3u8"}})
		_ = h.st.SetActiveJob(store.ActiveJob{JobID: "job-9", StartedAt: time.Now()})
		h.start()
		eventually(t, "delivery", func() bool { _, ok := h.orch.delivered("job-9"); return ok })
		h.stop()
		if fin, _ := h.orch.delivered("job-9"); fin.Status != protocol.JobCompleted {
			t.Fatalf("queued COMPLETED result was overwritten: %+v", fin)
		}
	})
}

func TestBusyRejectionAndDuplicateAssignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.tr.block = make(chan struct{})
		h.orch.enqueue(job("job-1"))
		var once sync.Once
		h.orch.syncHook = func(req protocol.SyncRequest) (*protocol.SyncResponse, bool) {
			if req.CurrentJobID != "job-1" {
				return nil, false
			}
			var resp *protocol.SyncResponse
			once.Do(func() { resp = &protocol.SyncResponse{Ack: true, AssignedJob: job("job-2")} })
			if resp == nil {
				resp = &protocol.SyncResponse{Ack: true, AssignedJob: job("job-1")} // duplicate
			}
			return resp, true
		}
		h.start()
		eventually(t, "job-2 rejected", func() bool { _, ok := h.orch.delivered("job-2"); return ok })
		time.Sleep(5 * time.Second) // several duplicate assignments of job-1
		close(h.tr.block)
		eventually(t, "job-1 done", func() bool { _, ok := h.orch.delivered("job-1"); return ok })
		h.stop()
		if fin, _ := h.orch.delivered("job-2"); fin.Status != protocol.JobFailed || !fin.Retryable {
			t.Fatalf("job-2 should be rejected as retryable: %+v", fin)
		}
		if n := h.tr.runCount(); n != 1 {
			t.Fatalf("duplicate assignment started %d transcodes", n)
		}
	})
}

func TestReassignedFinishedJobIsNotTranscodedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		_ = h.st.EnqueueResult(store.PendingResult{JobID: "job-1", CreatedAt: time.Now(),
			Request: protocol.FinalizeRequest{WorkerID: "test-pc", Status: protocol.JobCompleted}})
		h.orch.finalizeErr = func(_ string, n int) error {
			if n == 1 {
				return errNetwork
			}
			return nil
		}
		// The orchestrator keeps re-assigning job-1 until it receives the result
		// (as it would if it had requeued the job after missing the result).
		h.orch.syncHook = func(req protocol.SyncRequest) (*protocol.SyncResponse, bool) {
			for _, c := range h.orch.calls { // fakeOrch.mu is held by Sync
				if c.kind == "finalize" && c.jobID == "job-1" && c.err == nil {
					return nil, false
				}
			}
			return &protocol.SyncResponse{Ack: true, AssignedJob: job("job-1")}, true
		}
		h.start()
		eventually(t, "delivery", func() bool { _, ok := h.orch.delivered("job-1"); return ok })
		time.Sleep(10 * time.Second)
		h.stop()
		if h.tr.runCount() != 0 {
			t.Fatal("a job with a queued result was transcoded again")
		}
	})
}

func TestFFmpegMissingThenInstalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.capsErr = func(n int) error {
			if n == 1 {
				return errors.New("exec: ffmpeg: not found")
			}
			return nil
		}
		h.start()
		eventually(t, "busy sync", func() bool { return h.orch.lastSync().StatusReason == protocol.ReasonFFmpegUnavailable })
		eventually(t, "re-registration with capabilities", func() bool {
			for _, c := range h.orch.snapshot() {
				if c.kind == "register" && slices.Contains(c.reg.Capabilities, "libx264") {
					return true
				}
			}
			return false
		})
		eventually(t, "idle", func() bool { return h.orch.lastSync().Status == protocol.StatusIdle })
		h.stop()
	})
}

func TestNASUnavailableMeansNoJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.nasErr = errors.New("stat /mnt/nas: host is down")
		h.orch.enqueue(job("job-1"))
		h.start()
		eventually(t, "busy sync", func() bool { return h.orch.count("sync") >= 5 })
		if s := h.orch.lastSync(); s.Status != protocol.StatusBusy || s.StatusReason != protocol.ReasonNASUnavailable {
			t.Fatalf("got %+v", s)
		}
		if h.tr.runCount() != 0 {
			t.Fatal("job assigned while the NAS is down")
		}
		h.mu.Lock()
		h.nasErr = nil
		h.mu.Unlock()
		eventually(t, "job runs once NAS is back", func() bool { _, ok := h.orch.delivered("job-1"); return ok })
		h.stop()
	})
}

func TestServerCanTuneSyncInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.orch.regResp = &protocol.RegisterResponse{SyncIntervalSec: 10}
		h.start()
		time.Sleep(time.Minute)
		h.stop()
		// ~6 syncs in a minute at 10s (±10% jitter), not ~60 at the configured 1s.
		if n := h.orch.count("sync"); n < 5 || n > 9 {
			t.Fatalf("got %d syncs in a minute", n)
		}
	})
}
