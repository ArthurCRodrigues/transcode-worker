package fakeorch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// ===== test helpers =====

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// env is a fake orchestrator behind a real HTTP server.
type env struct {
	t     *testing.T
	srv   *Server
	http  *httptest.Server
	clock *fakeClock
}

func newEnv(t *testing.T, o Options) *env {
	t.Helper()
	clk := newClock()
	if o.Now == nil {
		o.Now = clk.Now
	}
	if o.SweepInterval == 0 {
		o.SweepInterval = -1 // tests drive the sweeper explicitly
	}
	if o.Seed == 0 {
		o.Seed = 42
	}
	s := New(o)
	hs := httptest.NewServer(s)
	t.Cleanup(func() {
		hs.Close()
		s.Close()
	})
	return &env{t: t, srv: s, http: hs, clock: clk}
}

// client is a minimal protocol client, like the worker's, for driving the fake.
type client struct {
	t      *testing.T
	base   string
	worker string
	token  string
	noHdrs bool
	hc     *http.Client
}

func (e *env) client(worker string) *client {
	return &client{t: e.t, base: e.http.URL, worker: worker, hc: &http.Client{Timeout: 10 * time.Second}}
}

// do sends a request; err is non-nil only for transport errors.
func (c *client) do(method, path string, body, out any) (int, error) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if !c.noHdrs {
		req.Header.Set(protocol.HeaderWorkerID, c.worker)
		req.Header.Set(protocol.HeaderProtocolVersion, fmt.Sprint(protocol.Version))
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode/100 == 2 && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode, nil
}

func (c *client) mustDo(method, path string, body, out any) int {
	c.t.Helper()
	code, err := c.do(method, path, body, out)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return code
}

func (c *client) register(caps ...string) int {
	c.t.Helper()
	if caps == nil {
		caps = []string{"h264", "libx264"}
	}
	return c.mustDo(http.MethodPost, protocol.PathRegister, protocol.RegisterRequest{
		WorkerID: c.worker, Capabilities: caps, Info: protocol.WorkerInfo{OS: "linux", Encoders: []string{"libx264"}},
	}, nil)
}

func (c *client) sync(status protocol.WorkerStatus, current string) (protocol.SyncResponse, int) {
	c.t.Helper()
	var resp protocol.SyncResponse
	code := c.mustDo(http.MethodPost, protocol.PathSync, protocol.SyncRequest{
		WorkerID: c.worker, Status: status, CurrentJobID: current,
	}, &resp)
	return resp, code
}

func (c *client) idle() (protocol.SyncResponse, int) { return c.sync(protocol.StatusIdle, "") }

func (c *client) running(job string) (protocol.SyncResponse, int) {
	return c.sync(protocol.StatusBusy, job)
}

func (c *client) progress(job string, p float64) int {
	c.t.Helper()
	return c.mustDo(http.MethodPatch, protocol.JobPath(job), protocol.JobUpdateRequest{
		WorkerID: c.worker, Status: protocol.JobProcessing, Progress: p,
	}, nil)
}

func (c *client) finalize(job string, req protocol.FinalizeRequest) int {
	c.t.Helper()
	req.WorkerID = c.worker
	return c.mustDo(http.MethodPost, protocol.FinalizePath(job), req, nil)
}

func completed(manifest string) protocol.FinalizeRequest {
	return protocol.FinalizeRequest{Status: protocol.JobCompleted, ManifestURL: manifest, Metrics: protocol.JobMetrics{TotalTimeMS: 1234}}
}

func failed(retryable bool, msg string) protocol.FinalizeRequest {
	return protocol.FinalizeRequest{Status: protocol.JobFailed, Retryable: retryable, ErrorMsg: msg, Metrics: protocol.JobMetrics{TotalTimeMS: 77}}
}

func testJob(id string) protocol.Job {
	return protocol.Job{
		JobID:      id,
		Input:      protocol.Input{SourceURL: "movies/" + id + ".mkv"},
		OutputBase: "processed/" + id,
		Outputs: []protocol.Output{
			{Resolution: "360p", Bitrate: "800k", Codec: "h264", DestPath: "processed/" + id + "/360p"},
			{Resolution: "240p", Bitrate: "400k", Codec: "h264", DestPath: "processed/" + id + "/240p"},
		},
		HLSSettings: protocol.HLSSettings{SegmentTime: 1},
	}
}

func (e *env) enqueue(id string) string {
	e.t.Helper()
	got, err := e.srv.Enqueue(testJob(id))
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) job(id string) Job {
	e.t.Helper()
	st := e.srv.Snapshot()
	j := st.Job(id)
	if j == nil {
		e.t.Fatalf("job %s not found", id)
	}
	return *j
}

func eventTypes(j Job) []string {
	var out []string
	for _, ev := range j.History {
		s := string(ev.Type)
		if ev.Type == EvRequeued {
			s += "(" + strings.SplitN(ev.Detail, ":", 2)[0] + ")"
		}
		out = append(out, s)
	}
	return out
}

func wantCode(t *testing.T, what string, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status %d, want %d", what, got, want)
	}
}

func wantState(t *testing.T, j Job, want JobState) {
	t.Helper()
	if j.State != want {
		t.Fatalf("job %s: state %s, want %s; history %v", j.ID, j.State, want, eventTypes(j))
	}
}

// ===== tests =====

func TestHappyPath(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	wantCode(t, "register", w.register(), 200)

	resp, code := w.idle()
	wantCode(t, "sync", code, 200)
	if !resp.Ack || resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" {
		t.Fatalf("expected j1 to be assigned, got %+v", resp)
	}
	if len(resp.AssignedJob.Outputs) != 2 {
		t.Fatalf("assigned job lost its outputs: %+v", resp.AssignedJob)
	}
	if resp, _ = w.running("j1"); resp.AssignedJob != nil || resp.CancelJobID != "" {
		t.Fatalf("unexpected sync answer while running: %+v", resp)
	}
	wantCode(t, "progress", w.progress("j1", 42), 200)
	if j := e.job("j1"); j.Progress != 42 || !j.Acknowledged || j.Attempts != 1 {
		t.Fatalf("progress/ack not recorded: %+v", j)
	}
	wantCode(t, "finalize", w.finalize("j1", completed("/processed/j1/master.m3u8")), 200)
	j := e.job("j1")
	wantState(t, j, JobCompleted)
	if j.ManifestURL != "/processed/j1/master.m3u8" || j.WorkerID != "w1" || j.Failures != 0 {
		t.Fatalf("bad completed job: %+v", j)
	}
	if got := strings.Join(eventTypes(j), ","); got != "enqueued,assigned,acknowledged,progress,completed" {
		t.Fatalf("history = %s", got)
	}
	st := e.srv.Snapshot()
	if w := st.Worker("w1"); w == nil || w.JobsCompleted != 1 {
		t.Fatalf("worker stats not updated: %+v", w)
	}
	if len(st.Violations) != 0 {
		t.Fatalf("unexpected violations: %+v", st.Violations)
	}
}

func TestOnlyIdleWorkersGetJobsInFIFOOrder(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("a")
	e.enqueue("b")
	w := e.client("w1")
	w.register()
	if resp, _ := w.sync(protocol.StatusBusy, ""); resp.AssignedJob != nil {
		t.Fatalf("BUSY worker got a job: %+v", resp.AssignedJob)
	}
	resp, _ := w.idle()
	if resp.AssignedJob == nil || resp.AssignedJob.JobID != "a" {
		t.Fatalf("want job a first, got %+v", resp.AssignedJob)
	}
	w2 := e.client("w2")
	w2.register()
	if resp, _ := w2.idle(); resp.AssignedJob == nil || resp.AssignedJob.JobID != "b" {
		t.Fatalf("want job b for w2, got %+v", resp.AssignedJob)
	}
	w3 := e.client("w3")
	w3.register()
	if resp, _ := w3.idle(); resp.AssignedJob != nil {
		t.Fatalf("queue should be empty, got %+v", resp.AssignedJob)
	}
}

func TestUnknownWorkerGets404(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.client("ghost")
	if _, code := w.idle(); code != 404 {
		t.Fatalf("sync from unregistered worker: %d, want 404", code)
	}
	if n := e.srv.Snapshot().Counters.NotRegistered; n != 1 {
		t.Fatalf("NotRegistered = %d", n)
	}
}

func TestReconcileRequeuesLostAssignment(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle() // assignment "lost in transit": the worker never saw it

	// The next sync says "idle, no job": the job is requeued and, as the
	// worker is idle, immediately handed out again.
	resp, _ := w.idle()
	if resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" {
		t.Fatalf("expected j1 to be reassigned, got %+v", resp)
	}
	j := e.job("j1")
	if got := strings.Join(eventTypes(j), ","); got != "enqueued,assigned,requeued(lost),assigned" {
		t.Fatalf("history = %s", got)
	}
	if j.Failures != 0 || j.Attempts != 0 || j.Assignments != 2 {
		t.Fatalf("a lost (unacknowledged) assignment must not count as a failure: %+v", j)
	}
	if e.srv.Snapshot().Counters.Requeues[ReasonLost] != 1 {
		t.Fatal("lost requeue not counted")
	}
}

func TestReconcileWorkerReportsDifferentJob(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	resp, _ := w.running("other")
	if resp.CancelJobID != "other" {
		t.Fatalf("worker running an unassigned job must be told to cancel it, got %+v", resp)
	}
	wantState(t, e.job("j1"), JobQueued)
}

func TestCancelJobHeldByAnotherWorker(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w1, w2 := e.client("w1"), e.client("w2")
	w1.register()
	w2.register()
	w1.idle()
	w1.running("j1")
	resp, _ := w2.running("j1")
	if resp.CancelJobID != "j1" {
		t.Fatalf("w2 must be told to cancel j1, got %+v", resp)
	}
	if j := e.job("j1"); j.State != JobAssigned || j.WorkerID != "w1" {
		t.Fatalf("j1 must stay with w1: %+v", j)
	}
}

func TestLeaseExpiry(t *testing.T) {
	e := newEnv(t, Options{LeaseTimeout: 10 * time.Second})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")

	e.clock.Advance(9 * time.Second)
	w.running("j1") // renews the lease
	e.clock.Advance(9 * time.Second)
	e.srv.Sweep()
	wantState(t, e.job("j1"), JobAssigned)

	e.clock.Advance(2 * time.Second) // 11s since the last sync
	e.srv.Sweep()
	j := e.job("j1")
	wantState(t, j, JobQueued)
	if j.Failures != 1 || j.WorkerID != "" {
		t.Fatalf("expired acknowledged attempt must count as a failure: %+v", j)
	}
	if last := j.History[len(j.History)-1]; last.Type != EvRequeued || !strings.HasPrefix(last.Detail, ReasonLeaseExpired) {
		t.Fatalf("last event = %+v", last)
	}
}

func TestLeaseSweptOnRequests(t *testing.T) {
	e := newEnv(t, Options{LeaseTimeout: 5 * time.Second})
	e.enqueue("j1")
	w1, w2 := e.client("w1"), e.client("w2")
	w1.register()
	w2.register()
	w1.idle()
	e.clock.Advance(6 * time.Second)
	// No explicit Sweep: the next request (from another worker) sweeps and
	// can immediately take over the job.
	resp, _ := w2.idle()
	if resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" {
		t.Fatalf("expected j1 to move to w2, got %+v", resp)
	}
}

func TestBackgroundSweeper(t *testing.T) {
	s := New(Options{LeaseTimeout: 30 * time.Millisecond, SweepInterval: 10 * time.Millisecond})
	defer s.Close()
	hs := httptest.NewServer(s)
	defer hs.Close()
	s.Enqueue(testJob("j1"))
	c := &client{t: t, base: hs.URL, worker: "w1", hc: http.DefaultClient}
	c.register()
	c.idle()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.WaitFor(ctx, func(st State) bool { return st.Job("j1").State == JobQueued }); err != nil {
		t.Fatalf("background sweeper did not requeue the job: %v", err)
	}
}

func TestFinalizeIsIdempotent(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")
	req := completed("/processed/j1/master.m3u8")
	wantCode(t, "finalize", w.finalize("j1", req), 200)
	wantCode(t, "duplicate finalize", w.finalize("j1", req), 200)

	// While its copy of the result awaits acknowledgement, the worker keeps
	// reporting the job: it must not be told to cancel, nor get new work.
	e.enqueue("j2")
	resp, _ := w.running("j1")
	if resp.CancelJobID != "" || resp.AssignedJob != nil {
		t.Fatalf("unexpected answer for a worker reporting its finished job: %+v", resp)
	}
	st := e.srv.Snapshot()
	if st.Counters.DuplicateFinalizes != 1 || st.Counters.Completed != 1 {
		t.Fatalf("counters: %+v", st.Counters)
	}
	if len(st.Violations) != 0 {
		t.Fatalf("violations: %+v", st.Violations)
	}
}

func TestDuplicateRetryableFailureAfterRequeue(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w1, w2 := e.client("w1"), e.client("w2")
	w1.register()
	w2.register()
	w1.idle()
	w1.running("j1")
	f := failed(true, "ffmpeg crashed")
	wantCode(t, "finalize", w1.finalize("j1", f), 200)
	wantState(t, e.job("j1"), JobQueued)
	if resp, _ := w2.idle(); resp.AssignedJob == nil {
		t.Fatal("j1 should go to w2")
	}
	// w1 never got our answer: it re-delivers the same result and keeps
	// reporting the job. Both are harmless.
	wantCode(t, "re-delivered finalize", w1.finalize("j1", f), 200)
	if resp, _ := w1.running("j1"); resp.CancelJobID != "j1" {
		// j1 now belongs to w2, so a cancel is expected here.
		t.Fatalf("expected cancel for a job now held by w2, got %+v", resp)
	}
	if j := e.job("j1"); j.State != JobAssigned || j.WorkerID != "w2" {
		t.Fatalf("duplicate must not disturb w2's attempt: %+v", j)
	}
}

func TestStaleFinalizeIsRejected(t *testing.T) {
	e := newEnv(t, Options{LeaseTimeout: 5 * time.Second})
	e.enqueue("j1")
	w1, w2 := e.client("w1"), e.client("w2")
	w1.register()
	w2.register()
	w1.idle()
	w1.running("j1")
	e.clock.Advance(6 * time.Second) // w1 partitioned away: lease expires
	if resp, _ := w2.idle(); resp.AssignedJob == nil {
		t.Fatal("j1 should move to w2")
	}
	wantCode(t, "stale finalize from w1", w1.finalize("j1", completed("/processed/j1/master.m3u8")), 409)
	if j := e.job("j1"); j.State != JobAssigned || j.WorkerID != "w2" {
		t.Fatalf("stale result must not change the job: %+v", j)
	}
	wantCode(t, "stale progress from w1", w1.progress("j1", 50), 409)
	w2.running("j1")
	wantCode(t, "finalize from w2", w2.finalize("j1", completed("/processed/j1/master.m3u8")), 200)
	st := e.srv.Snapshot()
	if st.Counters.StaleFinalizes != 1 || st.Counters.StaleProgress != 1 {
		t.Fatalf("counters: %+v", st.Counters)
	}
	wantCode(t, "late stale finalize after completion", w1.finalize("j1", failed(true, "x")), 409)
}

func TestUnknownJobEndpoints(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.client("w1")
	w.register()
	wantCode(t, "progress", w.progress("nope", 1), 404)
	wantCode(t, "finalize", w.finalize("nope", completed("/x/master.m3u8")), 404)
}

func TestRetryCapDeclaresJobDead(t *testing.T) {
	e := newEnv(t, Options{MaxAttempts: 3})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	for i := 0; i < 3; i++ {
		resp, _ := w.idle()
		if resp.AssignedJob == nil {
			t.Fatalf("attempt %d: no assignment; job %+v", i+1, e.job("j1"))
		}
		w.running("j1")
		f := failed(true, "boom")
		f.Metrics.TotalTimeMS = int64(i) // distinct payloads: distinct attempts
		wantCode(t, "finalize", w.finalize("j1", f), 200)
	}
	j := e.job("j1")
	wantState(t, j, JobDead)
	if j.Failures != 3 || j.Attempts != 3 {
		t.Fatalf("counts: %+v", j)
	}
	if resp, _ := w.idle(); resp.AssignedJob != nil {
		t.Fatal("dead job reassigned")
	}
}

func TestUnacknowledgedAssignmentsHaveAHardCap(t *testing.T) {
	e := newEnv(t, Options{MaxAttempts: 2})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	for i := 0; i < 10; i++ {
		w.idle() // every assignment is "lost"
	}
	if j := e.job("j1"); j.State != JobDead || j.Assignments != 8 {
		t.Fatalf("expected dead after 4*MaxAttempts assignments: %+v", j)
	}
}

func TestNonRetryableFailure(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")
	wantCode(t, "finalize", w.finalize("j1", failed(false, "input not found")), 200)
	j := e.job("j1")
	wantState(t, j, JobFailed)
	if j.ErrorMsg != "input not found" || j.WorkerID != "w1" {
		t.Fatalf("bad failed job: %+v", j)
	}
	wantCode(t, "duplicate", w.finalize("j1", failed(false, "input not found")), 200)
}

func TestContradictoryFinalizeIsAViolation(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.finalize("j1", completed("/processed/j1/master.m3u8"))
	wantCode(t, "contradictory finalize", w.finalize("j1", failed(false, "oops")), 409)
	if v := e.srv.Snapshot().Violations; len(v) != 1 || !strings.Contains(v[0].Detail, "contradictory") {
		t.Fatalf("violations: %+v", v)
	}
}

func TestInvalidFinalizeStatus(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	wantCode(t, "finalize", w.finalize("j1", protocol.FinalizeRequest{Status: "DONE"}), 400)
	if len(e.srv.Snapshot().Violations) != 1 {
		t.Fatal("expected a violation")
	}
}

func TestRestartForgetsWorkersKeepsJobs(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")
	e.srv.Restart()
	if _, code := w.running("j1"); code != 404 {
		t.Fatalf("after restart sync must 404, got %d", code)
	}
	// Progress and finalize keep working against the persistent job table.
	wantCode(t, "progress during restart", w.progress("j1", 60), 200)
	w.register()
	resp, code := w.running("j1")
	wantCode(t, "sync after re-register", code, 200)
	if resp.CancelJobID != "" {
		t.Fatalf("job must still be ours after a restart: %+v", resp)
	}
	j := e.job("j1")
	if j.State != JobAssigned || j.WorkerID != "w1" || j.Failures != 0 {
		t.Fatalf("job must survive the restart: %+v", j)
	}
	st := e.srv.Snapshot()
	if st.Counters.Restarts != 1 || st.Worker("w1").Registrations != 1 {
		t.Fatalf("restart bookkeeping: %+v %+v", st.Counters, st.Worker("w1"))
	}
}

func TestRestartAndLoseAssignments(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w1, w2 := e.client("w1"), e.client("w2")
	w1.register()
	w1.idle()
	w1.running("j1")
	e.srv.RestartAndLoseAssignments()
	j := e.job("j1")
	wantState(t, j, JobQueued)
	if j.Failures != 0 {
		t.Fatalf("an orchestrator restart is not the job's failure: %+v", j)
	}
	w2.register()
	if resp, _ := w2.idle(); resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" {
		t.Fatal("j1 should be reassigned to w2")
	}
	w1.register()
	if resp, _ := w1.running("j1"); resp.CancelJobID != "j1" {
		t.Fatalf("w1 must be told to abort j1, got %+v", resp)
	}
}

func TestAuth(t *testing.T) {
	e := newEnv(t, Options{AuthToken: "s3cret"})
	w := e.client("w1")
	wantCode(t, "no token", w.register(), 401)
	w.token = "wrong"
	wantCode(t, "wrong token", w.register(), 401)
	w.token = "s3cret"
	wantCode(t, "right token", w.register(), 200)
	if _, code := w.idle(); code != 200 {
		t.Fatalf("sync with token: %d", code)
	}
	resp, err := http.Get(e.http.URL + "/admin/summary")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantCode(t, "admin stays open", resp.StatusCode, 200)
	if n := e.srv.Snapshot().Counters.Unauthorized; n != 2 {
		t.Fatalf("Unauthorized = %d", n)
	}
}

func TestStrictHeaders(t *testing.T) {
	e := newEnv(t, Options{StrictHeaders: true})
	w := e.client("w1")
	w.register()
	if v := e.srv.Snapshot().Violations; len(v) != 0 {
		t.Fatalf("well-formed request flagged: %+v", v)
	}
	w.noHdrs = true
	w.idle()
	v := e.srv.Snapshot().Violations
	if len(v) != 2 {
		t.Fatalf("want 2 violations (missing worker id and version headers), got %+v", v)
	}
}

func TestCapabilityMatching(t *testing.T) {
	e := newEnv(t, Options{})
	job := testJob("hevc-job")
	for i := range job.Outputs {
		job.Outputs[i].Codec = "hevc_nvenc"
	}
	if _, err := e.srv.Enqueue(job); err != nil {
		t.Fatal(err)
	}
	h264 := e.client("h264-only")
	h264.register("h264", "libx264")
	if resp, _ := h264.idle(); resp.AssignedJob != nil {
		t.Fatal("h264-only worker got an hevc job")
	}
	if j := e.job("hevc-job"); !strings.Contains(j.Note, "cannot encode") {
		t.Fatalf("expected a scheduling note, got %q", j.Note)
	}
	// hevc family capability covers a specific hevc encoder (worker falls back).
	hevc := e.client("hevc")
	hevc.register("hevc", "libx265")
	if resp, _ := hevc.idle(); resp.AssignedJob == nil {
		t.Fatal("hevc-capable worker did not get the job")
	}
}

func TestIgnoreCapabilities(t *testing.T) {
	e := newEnv(t, Options{IgnoreCapabilities: true})
	job := testJob("j1")
	job.Outputs[0].Codec = "av1"
	e.srv.Enqueue(job)
	w := e.client("w1")
	w.register("h264")
	if resp, _ := w.idle(); resp.AssignedJob == nil {
		t.Fatal("IgnoreCapabilities must assign anyway")
	}
}

func TestProgressValidation(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	for _, p := range []float64{5, 7, 12, 55, 99} {
		w.progress("j1", p)
	}
	j := e.job("j1")
	n := 0
	for _, ev := range j.History {
		if ev.Type == EvProgress {
			n++
		}
	}
	if n != 4 { // 5 (first), 12, 55, 99: one event per 10% step
		t.Fatalf("progress events = %d, history %v", n, eventTypes(j))
	}
	w.progress("j1", 140)
	if len(e.srv.Snapshot().Violations) != 1 {
		t.Fatal("progress > 100 must be a violation")
	}
}

func TestWaitFor(t *testing.T) {
	e := newEnv(t, Options{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.enqueue("late")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := e.srv.WaitFor(ctx, func(st State) bool { return st.Job("late") != nil })
	if err != nil || st.Job("late") == nil {
		t.Fatalf("WaitFor: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if _, err := e.srv.WaitFor(ctx2, func(State) bool { return false }); err == nil {
		t.Fatal("WaitFor must return the context error")
	}
}

func TestEnqueueValidation(t *testing.T) {
	e := newEnv(t, Options{})
	id, err := e.srv.Enqueue(protocol.Job{Input: protocol.Input{SourceURL: "a.mkv"}})
	if err != nil || protocol.ValidateJobID(id) != nil {
		t.Fatalf("generated id %q: %v", id, err)
	}
	if _, err := e.srv.Enqueue(protocol.Job{JobID: id}); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if _, err := e.srv.Enqueue(protocol.Job{JobID: "../evil"}); err == nil {
		t.Fatal("invalid id accepted")
	}
}

func TestSnapshotIsADeepCopy(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	st := e.srv.Snapshot()
	st.Jobs[0].Spec.Outputs[0].Resolution = "mutated"
	st.Jobs[0].History[0].Type = "mutated"
	j := e.job("j1")
	if j.Spec.Outputs[0].Resolution == "mutated" || j.History[0].Type == "mutated" {
		t.Fatal("snapshot shares memory with the server")
	}
}

func TestConcurrentWorkersRace(t *testing.T) {
	e := newEnv(t, Options{SweepInterval: time.Millisecond, Now: time.Now})
	const jobs = 40
	for i := 0; i < jobs; i++ {
		e.enqueue(fmt.Sprintf("j%02d", i))
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := e.client(fmt.Sprintf("w%d", i))
			w.register()
			for k := 0; k < 200; k++ {
				resp, _ := w.idle()
				if resp.AssignedJob == nil {
					if e.srv.Snapshot().AllTerminal() {
						return
					}
					continue
				}
				id := resp.AssignedJob.JobID
				w.running(id)
				w.progress(id, 50)
				w.finalize(id, completed("/processed/"+id+"/master.m3u8"))
			}
		}(i)
	}
	wg.Wait()
	st := e.srv.Snapshot()
	if c := st.CountByState()[JobCompleted]; c != jobs {
		t.Fatalf("completed %d/%d", c, jobs)
	}
	for _, j := range st.Jobs {
		if j.Assignments != 1 {
			t.Fatalf("job %s assigned %d times (double assignment?)", j.ID, j.Assignments)
		}
	}
}

// ===== NAS output verification =====

// writeHLS writes a plausible HLS output for job under root.
func writeHLS(t *testing.T, root string, job protocol.Job) {
	t.Helper()
	var master strings.Builder
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	for _, o := range job.Outputs {
		dir := filepath.Join(root, filepath.FromSlash(o.DestPath))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		pl := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-PLAYLIST-TYPE:VOD\n"
		for i := 0; i < 3; i++ {
			seg := fmt.Sprintf("seg_%03d.ts", i)
			if err := os.WriteFile(filepath.Join(dir, seg), []byte("not really mpegts"), 0o644); err != nil {
				t.Fatal(err)
			}
			pl += fmt.Sprintf("#EXTINF:1.000000,\n%s\n", seg)
		}
		pl += "#EXT-X-ENDLIST\n"
		if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(pl), 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=928000,RESOLUTION=426x240\n%s/index.m3u8\n", o.Resolution)
	}
	base := filepath.Join(root, filepath.FromSlash(job.OutputBase))
	if err := os.WriteFile(filepath.Join(base, "master.m3u8"), []byte(master.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyJobOutput(t *testing.T) {
	job := testJob("movie")
	manifest := "/processed/movie/master.m3u8"
	cases := []struct {
		name    string
		mutate  func(root string)
		url     string
		wantErr string
	}{
		{name: "valid", url: manifest},
		{name: "empty manifest url", url: "", wantErr: "manifest_url is empty"},
		{name: "wrong manifest location", url: "/processed/movie/360p/index.m3u8", wantErr: "expected"},
		{name: "missing master", url: manifest, wantErr: "master playlist",
			mutate: func(root string) { os.Remove(filepath.Join(root, "processed/movie/master.m3u8")) }},
		{name: "unfinished rendition", url: manifest, wantErr: "EXT-X-ENDLIST",
			mutate: func(root string) {
				p := filepath.Join(root, "processed/movie/240p/index.m3u8")
				b, _ := os.ReadFile(p)
				os.WriteFile(p, []byte(strings.ReplaceAll(string(b), "#EXT-X-ENDLIST\n", "")), 0o644)
			}},
		{name: "missing segment", url: manifest, wantErr: "seg_001.ts",
			mutate: func(root string) { os.Remove(filepath.Join(root, "processed/movie/360p/seg_001.ts")) }},
		{name: "empty segment", url: manifest, wantErr: "empty",
			mutate: func(root string) { os.WriteFile(filepath.Join(root, "processed/movie/360p/seg_002.ts"), nil, 0o644) }},
		{name: "rendition not in master", url: manifest, wantErr: "does not reference",
			mutate: func(root string) {
				os.WriteFile(filepath.Join(root, "processed/movie/master.m3u8"),
					[]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/index.m3u8\n"), 0o644)
			}},
		{name: "variant without bandwidth", url: manifest, wantErr: "BANDWIDTH",
			mutate: func(root string) {
				os.WriteFile(filepath.Join(root, "processed/movie/master.m3u8"),
					[]byte("#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1x1\n360p/index.m3u8\n"), 0o644)
			}},
		{name: "escaping reference", url: manifest, wantErr: "escapes",
			mutate: func(root string) {
				os.WriteFile(filepath.Join(root, "processed/movie/master.m3u8"),
					[]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n../../../../etc/index.m3u8\n"), 0o644)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeHLS(t, root, job)
			if tc.mutate != nil {
				tc.mutate(root)
			}
			rep, err := VerifyJobOutput(root, &job, tc.url)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(rep.Playlists) != 2 || len(rep.Segments) != 6 || rep.Bytes == 0 {
					t.Fatalf("report: %+v", rep)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyFMP4InitSegment(t *testing.T) {
	root := t.TempDir()
	job := testJob("f")
	job.Outputs = job.Outputs[:1]
	writeHLS(t, root, job)
	p := filepath.Join(root, "processed/f/360p/index.m3u8")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), "#EXT-X-PLAYLIST-TYPE:VOD\n", "#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init.mp4\"\n", 1)), 0o644)
	if _, err := VerifyJobOutput(root, &job, "/processed/f/master.m3u8"); err == nil || !strings.Contains(err.Error(), "init.mp4") {
		t.Fatalf("missing init segment not detected: %v", err)
	}
	os.WriteFile(filepath.Join(root, "processed/f/360p/init.mp4"), []byte("init"), 0o644)
	if _, err := VerifyJobOutput(root, &job, "/processed/f/master.m3u8"); err != nil {
		t.Fatal(err)
	}
}

func TestCompletedOutputIsVerified(t *testing.T) {
	root := t.TempDir()
	e := newEnv(t, Options{NASRoot: root})
	e.enqueue("good")
	e.enqueue("bad")
	w := e.client("w1")
	w.register()

	w.idle()
	w.running("good")
	writeHLS(t, root, testJob("good"))
	wantCode(t, "valid output", w.finalize("good", completed("/processed/good/master.m3u8")), 200)
	wantState(t, e.job("good"), JobCompleted)

	w.idle()
	w.running("bad")
	writeHLS(t, root, testJob("bad"))
	os.Remove(filepath.Join(root, "processed/bad/240p/seg_000.ts"))
	start := time.Now()
	wantCode(t, "broken output", w.finalize("bad", completed("/processed/bad/master.m3u8")), 422)
	if time.Since(start) < 500*time.Millisecond {
		t.Fatal("verification should retry briefly before declaring a violation")
	}
	j := e.job("bad")
	wantState(t, j, JobQueued)
	if j.Failures != 1 {
		t.Fatalf("broken output must count as a failed attempt: %+v", j)
	}
	v := e.srv.Snapshot().Violations
	if len(v) != 1 || v[0].JobID != "bad" || !strings.Contains(v[0].Detail, "COMPLETED but the output is broken") {
		t.Fatalf("violations: %+v", v)
	}
}

func TestFindLeftovers(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"processed/a/720p", "processed/a/480p.staging-job1/x", "processed/b/360p.old-123", "movies"} {
		os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755)
	}
	os.WriteFile(filepath.Join(root, "processed/a/.master.m3u8.tmp-999"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "processed/a/master.m3u8"), []byte("x"), 0o644)
	got, err := FindLeftovers(root)
	if err != nil {
		t.Fatal(err)
	}
	want := "processed/a/.master.m3u8.tmp-999,processed/a/480p.staging-job1,processed/b/360p.old-123"
	if strings.Join(got, ",") != want {
		t.Fatalf("leftovers = %v, want %s", got, want)
	}
}

// Regression (found by the Storm chaos experiment): a worker fails attempt 1
// (retryable), gets the job again, completes attempt 2, and the answer to its
// COMPLETED is lost. Its re-delivery is a duplicate, not a contradiction of
// the attempt-1 failure.
func TestRedeliveredCompletionAfterEarlierFailureIsADuplicate(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")
	wantCode(t, "attempt 1 fails", w.finalize("j1", failed(true, "ffmpeg stalled")), 200)
	if resp, _ := w.idle(); resp.AssignedJob == nil {
		t.Fatal("j1 should come back to w1")
	}
	w.running("j1")
	done := completed("/processed/j1/master.m3u8")
	wantCode(t, "attempt 2 completes", w.finalize("j1", done), 200)
	wantCode(t, "re-delivery", w.finalize("j1", done), 200)
	wantCode(t, "re-delivery of the old failure", w.finalize("j1", failed(true, "ffmpeg stalled")), 200)
	st := e.srv.Snapshot()
	if len(st.Violations) != 0 {
		t.Fatalf("false violation: %+v", st.Violations)
	}
	if st.Job("j1").State != JobCompleted || st.Counters.DuplicateFinalizes != 2 {
		t.Fatalf("job %+v counters %+v", st.Job("j1"), st.Counters)
	}
}
