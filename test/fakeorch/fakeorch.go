// Package fakeorch is an in-memory orchestrator that speaks the worker
// protocol (pkg/protocol). It is used by the e2e and chaos tests, by the
// cmd/fake-orchestrator binary (try workers at home before writing a real
// orchestrator), and by the Docker home lab.
//
// It implements every orchestrator responsibility listed in pkg/protocol:
// reconciliation on every sync, job leases, idempotent finalize, 409 for stale
// results, a retry cap per job, and capability-aware assignment. It doubles as
// a test oracle: anything a correct worker must never do (a COMPLETED result
// whose HLS output is incomplete on the NAS, contradictory duplicate results,
// missing protocol headers in strict mode, ...) is recorded as a Violation.
//
// Fault hooks (SetFault) make it misbehave like a flaky NAS: errors, latency,
// and the nastiest one, "process the request, then lose the response", which
// forces the worker to rely on reconciliation and idempotent retries.
package fakeorch

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Options configures a Server. The zero value is usable.
type Options struct {
	// LeaseTimeout requeues a job whose assignee has not synced for this long. Default 30s.
	LeaseTimeout time.Duration
	// MaxAttempts is the number of failed attempts after which a job is dead. Default 5.
	// Attempts lost in transit (never acknowledged by the worker) or aborted by
	// an orchestrator restart do not count, but a job is also declared dead
	// after 4*MaxAttempts assignments whatever happened to them.
	MaxAttempts int
	// AuthToken, when set, is required as "Authorization: Bearer <token>" on
	// the worker API (/api/...). The admin API and dashboard stay open.
	AuthToken string
	// NASRoot, when set, enables output verification of COMPLETED results
	// (a broken output is a Violation and the job is requeued), source checks
	// for quick jobs, and leftover scans in the summary.
	NASRoot string
	// StrictHeaders records a Violation when a worker request lacks
	// X-Worker-ID / X-Protocol-Version or they disagree with the body.
	StrictHeaders bool
	// IgnoreCapabilities assigns jobs regardless of the codecs workers declared.
	IgnoreCapabilities bool
	// SyncIntervalSec is returned in RegisterResponse (0 = let the worker decide).
	SyncIntervalSec int
	// Seed seeds the fault-injection RNG (0 = random).
	Seed uint64
	// SweepInterval is how often the background lease sweeper runs; leases are
	// also swept on every request. 0 = LeaseTimeout/5 (between 50ms and 5s);
	// negative disables the background sweeper (tests call Sweep).
	SweepInterval time.Duration
	// Logger defaults to discarding everything.
	Logger *slog.Logger
	// Now is the clock (tests inject a fake one). Default time.Now.
	Now func() time.Time
}

// Endpoint names a worker-facing API endpoint (for fault injection and counters).
type Endpoint string

// Worker API endpoints.
const (
	EndpointRegister Endpoint = "register"
	EndpointSync     Endpoint = "sync"
	EndpointProgress Endpoint = "progress"
	EndpointFinalize Endpoint = "finalize"
)

// Endpoints lists every worker API endpoint.
var Endpoints = []Endpoint{EndpointRegister, EndpointSync, EndpointProgress, EndpointFinalize}

// Server is the fake orchestrator. Create it with New; it is an http.Handler.
type Server struct {
	opts Options
	log  *slog.Logger
	mux  *http.ServeMux

	mu         sync.Mutex
	workers    map[string]*Worker
	jobs       map[string]*Job
	order      []string // job ids in enqueue order
	finals     map[string][]acceptedFinal
	violations []Violation
	counters   Counters
	seq        int
	changed    chan struct{} // closed and replaced on every state change

	faultMu sync.Mutex
	faults  map[Endpoint]Fault
	rng     *rand.Rand

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// acceptedFinal remembers an accepted finalize so a re-delivery is recognised
// as a duplicate even after the job moved on.
type acceptedFinal struct {
	workerID   string
	assignment int // the job's assignment number when it was accepted
	req        protocol.FinalizeRequest
}

// New creates a Server and starts its lease sweeper (stop it with Close).
func New(o Options) *Server {
	if o.LeaseTimeout <= 0 {
		o.LeaseTimeout = 30 * time.Second
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 5
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	seed := o.Seed
	if seed == 0 {
		seed = rand.Uint64()
	}
	s := &Server{
		opts:     o,
		log:      o.Logger,
		workers:  map[string]*Worker{},
		jobs:     map[string]*Job{},
		finals:   map[string][]acceptedFinal{},
		counters: newCounters(),
		changed:  make(chan struct{}),
		faults:   map[Endpoint]Fault{},
		rng:      rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		stop:     make(chan struct{}),
	}
	s.routes()
	interval := o.SweepInterval
	if interval == 0 {
		interval = min(max(o.LeaseTimeout/5, 50*time.Millisecond), 5*time.Second)
	}
	if interval > 0 {
		s.wg.Add(1)
		go s.sweepLoop(interval)
	}
	return s
}

// Close stops the background lease sweeper. The handler keeps working.
func (s *Server) Close() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Options returns the effective options (defaults applied).
func (s *Server) Options() Options { return s.opts }

func (s *Server) routes() {
	m := http.NewServeMux()
	m.Handle("POST "+protocol.PathRegister, s.workerAPI(EndpointRegister, s.handleRegister))
	m.Handle("POST "+protocol.PathSync, s.workerAPI(EndpointSync, s.handleSync))
	m.Handle("PATCH /api/v1/jobs/{id}", s.workerAPI(EndpointProgress, s.handleProgress))
	m.Handle("POST /api/v1/jobs/{id}/finalize", s.workerAPI(EndpointFinalize, s.handleFinalize))
	s.adminRoutes(m)
	s.mux = m
}

func (s *Server) now() time.Time { return s.opts.Now() }

// notifyLocked wakes WaitFor callers. s.mu must be held.
func (s *Server) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// ===== Programmatic API =====

// ErrDuplicateJob is returned by Enqueue when the job id is already known.
var ErrDuplicateJob = errors.New("job id already exists")

// Enqueue adds a job to the queue and returns its id (generated when empty).
func (s *Server) Enqueue(job protocol.Job) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueueLocked(job)
}

func (s *Server) enqueueLocked(job protocol.Job) (string, error) {
	if job.JobID == "" {
		for {
			s.seq++
			id := fmt.Sprintf("job-%04d", s.seq)
			if _, ok := s.jobs[id]; !ok {
				job.JobID = id
				break
			}
		}
	}
	if err := protocol.ValidateJobID(job.JobID); err != nil {
		return "", err
	}
	if _, ok := s.jobs[job.JobID]; ok {
		return "", fmt.Errorf("%w: %s", ErrDuplicateJob, job.JobID)
	}
	now := s.now()
	j := &Job{ID: job.JobID, Spec: cloneSpec(job), State: JobQueued, CreatedAt: now, UpdatedAt: now}
	j.History = append(j.History, Event{At: now, Type: EvEnqueued, Detail: job.Input.SourceURL})
	s.jobs[j.ID] = j
	s.order = append(s.order, j.ID)
	s.log.Info("job enqueued", "job_id", j.ID, "source", job.Input.SourceURL, "outputs", len(job.Outputs))
	s.notifyLocked()
	return j.ID, nil
}

// Snapshot returns a deep copy of the current state.
func (s *Server) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Server) snapshotLocked() State {
	st := State{Now: s.now(), Counters: s.counters.clone()}
	st.Workers = make([]Worker, 0, len(s.workers))
	for _, w := range s.workers {
		st.Workers = append(st.Workers, w.clone())
	}
	sort.Slice(st.Workers, func(a, b int) bool { return st.Workers[a].ID < st.Workers[b].ID })
	st.Jobs = make([]Job, 0, len(s.order))
	for _, id := range s.order {
		st.Jobs = append(st.Jobs, s.jobs[id].clone())
	}
	st.Violations = append(make([]Violation, 0, len(s.violations)), s.violations...)
	return st
}

// WaitFor blocks until pred(state) is true or ctx is done, re-evaluating on
// every state change (and at least every 200ms, for time-based predicates).
// It returns the last state it evaluated.
func (s *Server) WaitFor(ctx context.Context, pred func(State) bool) (State, error) {
	t := time.NewTimer(200 * time.Millisecond)
	defer t.Stop()
	for {
		s.mu.Lock()
		ch := s.changed
		st := s.snapshotLocked()
		s.mu.Unlock()
		if pred(st) {
			return st, nil
		}
		t.Reset(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-ch:
		case <-t.C:
		}
	}
}

// Restart simulates an orchestrator restart with a persistent job table: all
// worker registrations are forgotten (their next sync gets 404 and they must
// re-register), jobs and assignments survive.
func (s *Server) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workers = map[string]*Worker{}
	s.counters.Restarts++
	s.log.Warn("simulated orchestrator restart: forgot all workers")
	s.notifyLocked()
}

// RestartAndLoseAssignments is Restart for an orchestrator that does not
// persist assignments: every assigned job goes back to the queue (reason
// orchestrator_restart). Workers still running those jobs get cancel_job_id
// when they report them.
func (s *Server) RestartAndLoseAssignments() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workers = map[string]*Worker{}
	s.counters.Restarts++
	s.counters.RestartsLosing++
	for _, id := range s.order {
		if j := s.jobs[id]; j.State == JobAssigned {
			s.requeueLocked(j, ReasonOrchestratorRestart, "assignments lost in restart")
		}
	}
	s.log.Warn("simulated orchestrator restart: forgot all workers and assignments")
	s.notifyLocked()
}

// Sweep requeues jobs whose lease expired. It runs on every request and on a
// background ticker; tests with an injected clock call it directly.
func (s *Server) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sweepLocked() {
		s.notifyLocked()
	}
}

func (s *Server) sweepLoop(every time.Duration) {
	defer s.wg.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

func (s *Server) sweepLocked() bool {
	now := s.now()
	changed := false
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == JobAssigned && now.Sub(j.LeaseAt) > s.opts.LeaseTimeout {
			s.requeueLocked(j, ReasonLeaseExpired,
				fmt.Sprintf("no sync from %s for %s", j.WorkerID, now.Sub(j.LeaseAt).Round(time.Millisecond)))
			changed = true
		}
	}
	return changed
}

// ===== Job state transitions (s.mu held) =====

func (s *Server) addEvent(j *Job, e Event) {
	e.At = s.now()
	j.History = append(j.History, e)
	j.UpdatedAt = e.At
}

func (s *Server) violationLocked(ep Endpoint, workerID, jobID, format string, args ...any) {
	v := Violation{At: s.now(), Endpoint: string(ep), WorkerID: workerID, JobID: jobID, Detail: fmt.Sprintf(format, args...)}
	s.violations = append(s.violations, v)
	if j := s.jobs[jobID]; j != nil {
		s.addEvent(j, Event{Type: EvViolation, WorkerID: workerID, Attempt: j.Assignments, Detail: v.Detail})
	}
	s.log.Error("PROTOCOL VIOLATION", "endpoint", ep, "worker_id", workerID, "job_id", jobID, "detail", v.Detail)
}

// attemptID stamps each assignment so results can be matched to it exactly.
func attemptID(j *Job) string { return fmt.Sprintf("%s#%d", j.ID, j.Assignments) }

func (s *Server) assignLocked(j *Job, w *Worker) {
	now := s.now()
	j.State = JobAssigned
	j.WorkerID = w.ID
	j.Assignments++
	j.Acknowledged = false
	j.Progress = 0
	j.Note = ""
	j.AssignedAt = now
	j.LeaseAt = now
	s.counters.Assignments++
	s.addEvent(j, Event{Type: EvAssigned, WorkerID: w.ID, Attempt: j.Assignments})
	s.log.Info("job assigned", "job_id", j.ID, "worker_id", w.ID, "assignment", j.Assignments)
}

func (s *Server) acknowledgeLocked(j *Job) {
	if j.Acknowledged {
		return
	}
	j.Acknowledged = true
	j.Attempts++
	s.addEvent(j, Event{Type: EvAcknowledged, WorkerID: j.WorkerID, Attempt: j.Assignments})
}

// requeueLocked puts an assigned job back in the queue, or declares it dead
// when it has failed too often.
func (s *Server) requeueLocked(j *Job, reason, detail string) {
	worker := j.WorkerID
	if j.Acknowledged && reason != ReasonOrchestratorRestart {
		j.Failures++
	}
	s.counters.Requeues[reason]++
	j.WorkerID = ""
	j.Acknowledged = false
	j.Progress = 0
	if j.Failures >= s.opts.MaxAttempts || j.Assignments >= 4*s.opts.MaxAttempts {
		j.State = JobDead
		j.FinishedAt = s.now()
		s.addEvent(j, Event{Type: EvDead, WorkerID: worker, Attempt: j.Assignments,
			Detail: fmt.Sprintf("%s after %d failed attempts / %d assignments: %s", reason, j.Failures, j.Assignments, detail)})
		s.log.Error("job is dead", "job_id", j.ID, "reason", reason, "failures", j.Failures, "assignments", j.Assignments)
		return
	}
	j.State = JobQueued
	s.addEvent(j, Event{Type: EvRequeued, WorkerID: worker, Attempt: j.Assignments, Detail: reason + ": " + detail})
	s.log.Warn("job requeued", "job_id", j.ID, "worker_id", worker, "reason", reason, "detail", detail)
}

// nextJobLocked picks the oldest queued job the worker can encode.
func (s *Server) nextJobLocked(w *Worker) *Job {
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State != JobQueued {
			continue
		}
		if missing := s.missingCapability(w, &j.Spec); missing != "" {
			j.Note = fmt.Sprintf("%s cannot encode %q", w.ID, missing)
			continue
		}
		return j
	}
	return nil
}

func (s *Server) missingCapability(w *Worker, job *protocol.Job) string {
	if s.opts.IgnoreCapabilities || len(w.Capabilities) == 0 {
		return ""
	}
	have := map[string]bool{}
	for _, c := range w.Capabilities {
		have[strings.ToLower(c)] = true
	}
	for _, o := range job.Outputs {
		c := strings.ToLower(o.Codec)
		if c == "" || have[c] || have[codecFamily(c)] {
			continue
		}
		return o.Codec
	}
	return ""
}

// codecFamily maps an encoder name to its codec family ("libx264" -> "h264").
func codecFamily(c string) string {
	switch {
	case c == "h264" || c == "avc" || c == "libx264" || c == "libopenh264" || strings.HasPrefix(c, "h264_"):
		return "h264"
	case c == "hevc" || c == "h265" || c == "libx265" || strings.HasPrefix(c, "hevc_"):
		return "hevc"
	case c == "av1" || c == "libsvtav1" || c == "libaom-av1" || c == "librav1e" || strings.HasPrefix(c, "av1_"):
		return "av1"
	case c == "vp9" || c == "libvpx-vp9" || strings.HasPrefix(c, "vp9_"):
		return "vp9"
	}
	return c
}

// ===== Worker API =====

const maxBody = 1 << 20

type apiFunc func(w http.ResponseWriter, r *http.Request) (status int, body any)

// workerAPI wraps a protocol handler with auth, counters, fault injection and
// lease sweeping. Handlers return (status, body) so a "drop the response"
// fault can commit the state change and then discard the answer.
func (s *Server) workerAPI(ep Endpoint, fn apiFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.counters.Requests[string(ep)]++
		s.mu.Unlock()

		if !s.authorized(r) {
			s.mu.Lock()
			s.counters.Unauthorized++
			s.mu.Unlock()
			writeJSON(w, http.StatusUnauthorized, errorBody("missing or invalid bearer token"))
			return
		}

		d := s.decideFault(ep)
		if d.latency > 0 {
			t := time.NewTimer(d.latency)
			select {
			case <-r.Context().Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
		if d.err {
			writeJSON(w, http.StatusInternalServerError, errorBody("injected fault: internal error"))
			return
		}

		s.Sweep()
		status, body := fn(w, r)
		if d.drop {
			s.dropResponse(w, d.dropAs500)
			return
		}
		writeJSON(w, status, body)
	})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.opts.AuthToken == "" {
		return true
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(s.opts.AuthToken)) == 1
}

// decodeBody reads a JSON body; on error it returns a 400 answer.
func decodeBody(r *http.Request, v any) (int, any, bool) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return http.StatusBadRequest, errorBody("read body: " + err.Error()), false
	}
	if len(data) > maxBody {
		return http.StatusRequestEntityTooLarge, errorBody("body too large"), false
	}
	if err := json.Unmarshal(data, v); err != nil {
		return http.StatusBadRequest, errorBody("invalid JSON: " + err.Error()), false
	}
	return 0, nil, true
}

// checkHeaders records violations of the request-header contract (strict mode).
func (s *Server) checkHeadersLocked(ep Endpoint, r *http.Request, bodyWorkerID, jobID string) {
	if !s.opts.StrictHeaders {
		return
	}
	hw := r.Header.Get(protocol.HeaderWorkerID)
	switch {
	case hw == "":
		s.violationLocked(ep, bodyWorkerID, jobID, "missing %s header", protocol.HeaderWorkerID)
	case bodyWorkerID != "" && hw != bodyWorkerID:
		s.violationLocked(ep, bodyWorkerID, jobID, "%s header %q disagrees with body worker_id %q", protocol.HeaderWorkerID, hw, bodyWorkerID)
	}
	if v := r.Header.Get(protocol.HeaderProtocolVersion); v != fmt.Sprint(protocol.Version) {
		s.violationLocked(ep, bodyWorkerID, jobID, "%s header is %q, want %d", protocol.HeaderProtocolVersion, v, protocol.Version)
	}
}

func workerIDOf(r *http.Request, body string) string {
	if body != "" {
		return body
	}
	return r.Header.Get(protocol.HeaderWorkerID)
}

func (s *Server) handleRegister(_ http.ResponseWriter, r *http.Request) (int, any) {
	var req protocol.RegisterRequest
	if code, body, ok := decodeBody(r, &req); !ok {
		return code, body
	}
	if req.WorkerID == "" {
		return http.StatusBadRequest, errorBody("worker_id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkHeadersLocked(EndpointRegister, r, req.WorkerID, "")
	now := s.now()
	w := s.workers[req.WorkerID]
	if w == nil {
		w = &Worker{ID: req.WorkerID, RegisteredAt: now}
		s.workers[req.WorkerID] = w
	}
	w.Registrations++
	w.Capabilities = append([]string(nil), req.Capabilities...)
	w.Info = req.Info
	w.LastSeen = now
	s.counters.Registrations++
	s.log.Info("worker registered", "worker_id", w.ID, "registrations", w.Registrations,
		"host", req.Info.Hostname, "os", req.Info.OS, "arch", req.Info.Arch, "encoders", req.Info.Encoders)
	s.notifyLocked()
	return http.StatusOK, protocol.RegisterResponse{SyncIntervalSec: s.opts.SyncIntervalSec}
}

func (s *Server) handleSync(_ http.ResponseWriter, r *http.Request) (int, any) {
	var req protocol.SyncRequest
	if code, body, ok := decodeBody(r, &req); !ok {
		return code, body
	}
	id := workerIDOf(r, req.WorkerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkHeadersLocked(EndpointSync, r, req.WorkerID, req.CurrentJobID)
	w := s.workers[id]
	if w == nil {
		s.counters.NotRegistered++
		return http.StatusNotFound, errorBody("unknown worker; register first")
	}
	now := s.now()
	w.LastSeen = now
	w.Syncs++
	w.Status = req.Status
	w.StatusReason = req.StatusReason
	w.Stats = req.HardwareStats
	w.CurrentJobID = req.CurrentJobID
	w.CurrentJobProgress = req.CurrentJobProgress
	if req.CurrentJobProgress < 0 || req.CurrentJobProgress > 100 {
		s.violationLocked(EndpointSync, id, req.CurrentJobID, "current_job_progress %v outside 0-100", req.CurrentJobProgress)
	}

	resp := protocol.SyncResponse{Ack: true}

	// Reconcile what we think the worker holds with what it reports.
	held := false
	for _, jid := range s.order {
		j := s.jobs[jid]
		if j.State != JobAssigned || j.WorkerID != id {
			continue
		}
		if req.CurrentJobID == j.ID {
			held = true
			j.LeaseAt = now
			s.acknowledgeLocked(j)
			if req.CurrentJobProgress > j.Progress {
				j.Progress = req.CurrentJobProgress
			}
			continue
		}
		reported := req.CurrentJobID
		if reported == "" {
			reported = "no job"
		}
		s.requeueLocked(j, ReasonLost, fmt.Sprintf("%s reported %s", id, reported))
	}

	// The worker runs (or reports) a job that is not its own: tell it to stop.
	// Exception: a job this worker already finalized; it keeps reporting it
	// until its own copy of the result is acknowledged.
	if c := req.CurrentJobID; c != "" && !held {
		j := s.jobs[c]
		if !(j != nil && j.State.Terminal() && j.WorkerID == id) && !s.isOwnDuplicateLocked(c, id) {
			resp.CancelJobID = c
			s.counters.CancelsSent++
			if j != nil {
				s.addEvent(j, Event{Type: EvCancelSent, WorkerID: id, Detail: "worker reported a job it does not hold"})
			}
		}
	}

	if req.Status == protocol.StatusIdle && req.CurrentJobID == "" && !held {
		if j := s.nextJobLocked(w); j != nil {
			s.assignLocked(j, w)
			spec := cloneSpec(j.Spec)
			spec.AttemptID = attemptID(j)
			resp.AssignedJob = &spec
		}
	}
	s.notifyLocked()
	return http.StatusOK, resp
}

// isOwnDuplicateLocked: the worker reports a job whose result from this same
// worker was already accepted (e.g. a retryable FAILED that requeued it) and
// is presumably still in its outbox because our answer was lost.
func (s *Server) isOwnDuplicateLocked(jobID, workerID string) bool {
	for _, f := range s.finals[jobID] {
		if f.workerID == workerID {
			j := s.jobs[jobID]
			return j == nil || j.State != JobAssigned
		}
	}
	return false
}

func (s *Server) handleProgress(_ http.ResponseWriter, r *http.Request) (int, any) {
	jobID := r.PathValue("id")
	var req protocol.JobUpdateRequest
	if code, body, ok := decodeBody(r, &req); !ok {
		return code, body
	}
	wid := workerIDOf(r, req.WorkerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkHeadersLocked(EndpointProgress, r, req.WorkerID, jobID)
	j := s.jobs[jobID]
	if j == nil {
		return http.StatusNotFound, errorBody("unknown job")
	}
	if j.State != JobAssigned || j.WorkerID != wid {
		s.counters.StaleProgress++
		s.addEvent(j, Event{Type: EvStaleProgress, WorkerID: wid, Progress: req.Progress,
			Detail: fmt.Sprintf("job is %s (holder %q)", j.State, j.WorkerID)})
		s.notifyLocked()
		return http.StatusConflict, errorBody("job is not assigned to this worker")
	}
	if req.Progress < 0 || req.Progress > 100 {
		s.violationLocked(EndpointProgress, wid, jobID, "progress %v outside 0-100", req.Progress)
	}
	s.acknowledgeLocked(j)
	bucket := int(req.Progress / 10)
	if bucket != int(j.Progress/10) || !hasProgressEvent(j) {
		s.addEvent(j, Event{Type: EvProgress, WorkerID: wid, Attempt: j.Assignments, Progress: req.Progress})
	}
	j.Progress = req.Progress
	s.notifyLocked()
	return http.StatusOK, map[string]bool{"ack": true}
}

func hasProgressEvent(j *Job) bool {
	for i := len(j.History) - 1; i >= 0; i-- {
		switch j.History[i].Type {
		case EvProgress:
			return true
		case EvAssigned:
			return false
		}
	}
	return false
}

func (s *Server) handleFinalize(_ http.ResponseWriter, r *http.Request) (int, any) {
	jobID := r.PathValue("id")
	var req protocol.FinalizeRequest
	if code, body, ok := decodeBody(r, &req); !ok {
		return code, body
	}
	wid := workerIDOf(r, req.WorkerID)

	s.mu.Lock()
	s.checkHeadersLocked(EndpointFinalize, r, req.WorkerID, jobID)
	j := s.jobs[jobID]
	if j == nil {
		s.mu.Unlock()
		return http.StatusNotFound, errorBody("unknown job")
	}
	if req.Status != protocol.JobCompleted && req.Status != protocol.JobFailed {
		s.violationLocked(EndpointFinalize, wid, jobID, "finalize status %q is neither COMPLETED nor FAILED", req.Status)
		s.notifyLocked()
		s.mu.Unlock()
		return http.StatusBadRequest, errorBody("status must be COMPLETED or FAILED")
	}
	if code, body, done := s.finalizeDuplicateOrStaleLocked(j, wid, &req); done {
		s.notifyLocked()
		s.mu.Unlock()
		return code, body
	}
	assignment := j.Assignments
	spec := cloneSpec(j.Spec)
	s.mu.Unlock()

	// Verify the output outside the lock (it reads the NAS and may retry).
	var verifyErr error
	if req.Status == protocol.JobCompleted {
		verifyErr = s.verifyCompleted(&spec, req.ManifestURL)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.notifyLocked()
	if j.State != JobAssigned || j.WorkerID != wid || j.Assignments != assignment {
		// The job moved on while we were verifying.
		if code, body, done := s.finalizeDuplicateOrStaleLocked(j, wid, &req); done {
			return code, body
		}
	}
	s.acknowledgeLocked(j)
	w := s.workers[wid] // may be nil after a simulated restart
	if req.Status == protocol.JobCompleted {
		if verifyErr != nil {
			s.violationLocked(EndpointFinalize, wid, jobID, "COMPLETED but the output is broken: %v", verifyErr)
			s.requeueLocked(j, ReasonInvalidOutput, verifyErr.Error())
			return http.StatusUnprocessableEntity, errorBody("output verification failed: " + verifyErr.Error())
		}
		s.finals[jobID] = append(s.finals[jobID], acceptedFinal{workerID: wid, assignment: j.Assignments, req: req})
		r := req
		j.Result = &r
		j.State = JobCompleted
		j.ManifestURL = req.ManifestURL
		j.ErrorMsg = ""
		j.Progress = 100
		j.FinishedAt = s.now()
		s.counters.Completed++
		if w != nil {
			w.JobsCompleted++
		}
		s.addEvent(j, Event{Type: EvCompleted, WorkerID: wid, Attempt: j.Assignments, Detail: req.ManifestURL})
		s.log.Info("job completed", "job_id", jobID, "worker_id", wid, "manifest", req.ManifestURL,
			"total_ms", req.Metrics.TotalTimeMS)
		return http.StatusOK, map[string]bool{"ack": true}
	}

	s.finals[jobID] = append(s.finals[jobID], acceptedFinal{workerID: wid, assignment: j.Assignments, req: req})
	r2 := req
	j.Result = &r2
	j.ErrorMsg = req.ErrorMsg
	s.counters.FailedResults++
	if w != nil {
		w.JobsFailed++
	}
	s.addEvent(j, Event{Type: EvFailed, WorkerID: wid, Attempt: j.Assignments, Retryable: req.Retryable, Detail: req.ErrorMsg})
	s.log.Warn("job attempt failed", "job_id", jobID, "worker_id", wid, "retryable", req.Retryable, "error", req.ErrorMsg)
	if req.Retryable {
		s.requeueLocked(j, ReasonRetryableFailure, req.ErrorMsg)
		if j.State == JobDead {
			j.WorkerID = wid
		}
	} else {
		j.State = JobFailed
		j.FinishedAt = s.now()
	}
	return http.StatusOK, map[string]bool{"ack": true}
}

// finalizeDuplicateOrStaleLocked answers re-deliveries (200) and results from
// workers that no longer hold the job (409). done=false means "apply it".
func (s *Server) finalizeDuplicateOrStaleLocked(j *Job, wid string, req *protocol.FinalizeRequest) (int, any, bool) {
	finals := s.finals[j.ID]
	// A re-delivery of any result this worker already got accepted (for this
	// or an earlier attempt) is a duplicate: acknowledge it again.
	for _, f := range finals {
		if f.workerID == wid && reflect.DeepEqual(f.req, *req) {
			s.counters.DuplicateFinalizes++
			s.addEvent(j, Event{Type: EvDuplicateFinalize, WorkerID: wid, Detail: req.Status})
			return http.StatusOK, map[string]any{"ack": true, "duplicate": true}, true
		}
	}
	if j.State == JobAssigned && j.WorkerID == wid {
		if req.AttemptID == "" || req.AttemptID == attemptID(j) {
			return 0, nil, false
		}
		// Same worker, but a result for an earlier assignment of the job.
		s.counters.StaleFinalizes++
		s.addEvent(j, Event{Type: EvStaleFinalize, WorkerID: wid, Retryable: req.Retryable,
			Detail: fmt.Sprintf("%s for attempt %s; current attempt is %s", req.Status, req.AttemptID, attemptID(j))})
		return http.StatusConflict, errorBody("result is for an earlier attempt"), true
	}
	if j.State.Terminal() && j.WorkerID == wid {
		// Compare with the result that made the job terminal: same worker,
		// same attempt, different outcome is a contradiction.
		if n := len(finals); n > 0 {
			last := finals[n-1]
			if last.workerID == wid && last.assignment == j.Assignments && last.req.Status != req.Status {
				s.violationLocked(EndpointFinalize, wid, j.ID, "contradictory finalize: %s after %s for the same attempt", req.Status, last.req.Status)
				return http.StatusConflict, errorBody("contradicts the result already accepted"), true
			}
		}
		// Same worker re-sent a different payload for the job it finished
		// (same status): treat as a duplicate.
		s.counters.DuplicateFinalizes++
		s.addEvent(j, Event{Type: EvDuplicateFinalize, WorkerID: wid, Detail: req.Status + " (payload differs)"})
		return http.StatusOK, map[string]any{"ack": true, "duplicate": true}, true
	}
	s.counters.StaleFinalizes++
	s.addEvent(j, Event{Type: EvStaleFinalize, WorkerID: wid, Retryable: req.Retryable,
		Detail: fmt.Sprintf("%s from non-assignee; job is %s (holder %q) %s", req.Status, j.State, j.WorkerID, req.ErrorMsg)})
	s.log.Info("stale finalize rejected", "job_id", j.ID, "worker_id", wid, "status", req.Status, "job_state", j.State)
	return http.StatusConflict, errorBody("job is not assigned to this worker"), true
}

// verifyCompleted checks a COMPLETED job's output on the NAS, retrying briefly:
// another worker that still believes it holds the job may be swapping the
// same rendition directory at this very moment.
func (s *Server) verifyCompleted(spec *protocol.Job, manifestURL string) error {
	if s.opts.NASRoot == "" {
		if manifestURL == "" {
			return errors.New("manifest_url is empty")
		}
		return nil
	}
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if _, err = VerifyJobOutput(s.opts.NASRoot, spec, manifestURL); err == nil {
			return nil
		}
	}
	return err
}

// ===== helpers =====

func errorBody(msg string) map[string]string { return map[string]string{"error": msg} }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}
