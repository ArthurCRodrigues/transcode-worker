// Package agent is the worker runtime: it registers with the orchestrator,
// heartbeats, accepts one job at a time, reports progress, delivers results
// durably, recovers from crashes and shuts down gracefully.
//
// Concurrency model (deliberately small):
//
//   - the control loop goroutine owns every "control" conversation with the
//     orchestrator: register, deliver queued results, sync. Running them in one
//     goroutine gives a crucial ordering guarantee for free: a job's result is
//     always delivered BEFORE the sync that reports the worker idle, so the
//     orchestrator never mistakes a finished job for a lost one;
//   - at most one job goroutine runs a transcode, plus its progress reporter;
//   - everything else is plain function calls.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/backoff"
	"github.com/ArthurCRodrigues/transcode-worker/internal/media"
	"github.com/ArthurCRodrigues/transcode-worker/internal/orchestrator"
	"github.com/ArthurCRodrigues/transcode-worker/internal/store"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Orchestrator is the subset of *orchestrator.Client the agent uses.
type Orchestrator interface {
	Register(ctx context.Context, req protocol.RegisterRequest) (*protocol.RegisterResponse, error)
	Sync(ctx context.Context, req protocol.SyncRequest) (*protocol.SyncResponse, error)
	UpdateJob(ctx context.Context, jobID string, req protocol.JobUpdateRequest) error
	Finalize(ctx context.Context, jobID string, req protocol.FinalizeRequest) error
}

// Transcoder is the subset of *media.Transcoder the agent uses.
type Transcoder interface {
	Run(ctx context.Context, job *media.ResolvedJob, h media.Hooks) (*media.Result, error)
	WorkDir(jobID string) string
}

// Store is the subset of *store.Store the agent uses.
type Store interface {
	EnqueueResult(r store.PendingResult) error
	PendingResults() ([]store.PendingResult, error)
	HasPendingResult(jobID string) (bool, error)
	AckResult(jobID string) error
	SetActiveJob(a store.ActiveJob) error
	ActiveJob() (*store.ActiveJob, error)
	ClearActiveJob() error
}

// Env is everything the agent touches outside itself. Production wiring
// lives in cmd/transcode-worker; tests substitute fakes.
type Env struct {
	Client Orchestrator
	Store  Store
	// DetectCapabilities finds what this machine can encode. Called at start
	// and retried periodically while it fails (ffmpeg missing or broken).
	DetectCapabilities func(ctx context.Context) (*media.Capabilities, error)
	// NewTranscoder builds a transcoder for the detected capabilities.
	NewTranscoder func(caps *media.Capabilities) Transcoder
	// Resolve validates a job and maps it onto the local NAS mount.
	Resolve func(job *protocol.Job) (*media.ResolvedJob, error)
	// SampleStats returns current host load.
	SampleStats func(ctx context.Context) (protocol.HardwareStats, error)
	// CheckNAS reports whether the NAS share is reachable; write=true also
	// proves it is writable. Must return within a few seconds even if the
	// mount is hung.
	CheckNAS func(ctx context.Context, write bool) error
	// Crash recovery helpers.
	KillOrphan      func(pid int, marker string) (bool, error)
	RemoveLeftovers func(destDirs []string, jobID string) error
	CleanupScratch  func() error
	// KeepAwake, if set, stops the computer from sleeping until release is called.
	KeepAwake func(reason string) (release func())
	// Info is static host information sent at registration. Capability
	// fields (FFmpegVersion, Encoders, HWAccels) are filled in by the agent.
	Info   protocol.WorkerInfo
	Logger *slog.Logger
}

// Settings are the agent's tunables.
type Settings struct {
	WorkerID     string
	SyncInterval time.Duration // heartbeat period (the orchestrator may override it)
	// The rest have sensible defaults (see withDefaults).
	ProgressInterval      time.Duration // how often progress is PATCHed while transcoding
	NASCheckInterval      time.Duration // how often the idle worker checks the NAS is reachable
	NASWriteCheckInterval time.Duration // how often it also proves the NAS is writable
	CapsRetryInterval     time.Duration // how often capability detection is retried while ffmpeg is broken
	RequestTimeout        time.Duration // per orchestrator request
	MaxBackoff            time.Duration // cap for retry delays while the orchestrator is unreachable
	JobStopTimeout        time.Duration // how long shutdown waits for the job goroutine
	ShutdownFlushTimeout  time.Duration // how long shutdown tries to deliver queued results
}

func (s Settings) withDefaults() Settings {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&s.SyncInterval, 5*time.Second)
	def(&s.ProgressInterval, 5*time.Second)
	def(&s.NASCheckInterval, 30*time.Second)
	// Writing a probe file wakes the NAS disks; do it rarely so they can spin
	// down at night. Publish failures are retried anyway.
	def(&s.NASWriteCheckInterval, 30*time.Minute)
	def(&s.CapsRetryInterval, time.Minute)
	def(&s.RequestTimeout, 10*time.Second)
	def(&s.MaxBackoff, 30*time.Second)
	def(&s.JobStopTimeout, 20*time.Second)
	def(&s.ShutdownFlushTimeout, 5*time.Second)
	return s
}

// Cancellation causes for a running job.
var (
	errCancelledByOrchestrator = errors.New("cancelled by the orchestrator")
	errJobGone                 = errors.New("the orchestrator reassigned the job")
	errShuttingDown            = errors.New("worker shutting down")
)

// maxErrorMsg bounds the error text sent to the orchestrator.
const maxErrorMsg = 2000

// Agent is the worker runtime. Create with New, then call Run once.
type Agent struct {
	env Env
	set Settings
	log *slog.Logger

	wake chan struct{} // pokes the control loop (job finished, result queued)

	mu         sync.Mutex
	caps       *media.Capabilities // nil while ffmpeg is unusable
	tr         Transcoder
	job        *runningJob // nil when idle
	interval   time.Duration
	shutting   bool
	jobEndedAt time.Time // the first load sample after a job still includes ffmpeg

	jobsCtx context.Context // parent of job contexts; cancelled on shutdown
	jobWG   sync.WaitGroup

	// Owned by the control loop goroutine (and by shutdown, after the loop exits).
	nasErr        error
	lastNASCheck  time.Time
	lastNASWrite  time.Time
	lastCapsCheck time.Time
}

// runningJob is the job in progress.
type runningJob struct {
	id       string
	attempt  string // protocol.Job.AttemptID, echoed back
	ctx      context.Context
	cancel   context.CancelCauseFunc
	finished chan struct{} // closed when the transcode returns

	mu       sync.Mutex
	progress media.Progress
}

func (j *runningJob) setProgress(p media.Progress) {
	j.mu.Lock()
	j.progress = p
	j.mu.Unlock()
}

func (j *runningJob) getProgress() media.Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.progress
}

// New creates an agent. It does no I/O.
func New(env Env, set Settings) *Agent {
	set = set.withDefaults()
	log := env.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Agent{
		env:      env,
		set:      set,
		log:      log,
		wake:     make(chan struct{}, 1),
		interval: set.SyncInterval,
	}
}

// Run blocks until ctx is cancelled, then shuts down gracefully: the running
// job is stopped and reported as a retryable failure, and queued results get
// a last chance to be delivered. It always returns nil once shutdown completes;
// unrecoverable setup problems are the caller's to detect before calling Run.
func (a *Agent) Run(ctx context.Context) error {
	a.recoverFromCrash()
	if a.env.CleanupScratch != nil {
		if err := a.env.CleanupScratch(); err != nil {
			a.log.Warn("could not clean leftover scratch files", "error", err)
		}
	}
	a.detectCapabilities(ctx)

	jobsCtx, cancelJobs := context.WithCancelCause(context.Background())
	defer cancelJobs(nil)
	a.jobsCtx = jobsCtx

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		a.controlLoop(ctx)
	}()

	<-ctx.Done()
	a.log.Info("shutting down")
	a.mu.Lock()
	a.shutting = true
	a.mu.Unlock()
	cancelJobs(errShuttingDown)
	<-loopDone
	a.waitForJob()
	a.shutdownFlush()
	a.log.Info("stopped")
	return nil
}

// waitForJob waits (bounded) for the job goroutine to record its result.
func (a *Agent) waitForJob() {
	done := make(chan struct{})
	go func() {
		a.jobWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(a.set.JobStopTimeout):
		a.log.Error("job did not stop in time; exiting anyway (it will be reported on next start)")
	}
}

// shutdownFlush tries, briefly, to deliver queued results and tell the
// orchestrator to stop sending work.
func (a *Agent) shutdownFlush() {
	ctx, cancel := context.WithTimeout(context.Background(), a.set.ShutdownFlushTimeout)
	defer cancel()
	if err := a.flushOutbox(ctx); err != nil {
		a.log.Warn("some results could not be delivered before exit; they are saved and will be sent on next start", "error", err)
	}
	if _, err := a.env.Client.Sync(ctx, a.buildSyncRequest(ctx)); err != nil {
		a.log.Debug("final sync failed", "error", err)
	}
}

// ===== Control loop =====

func (a *Agent) controlLoop(ctx context.Context) {
	var (
		registered     bool
		retry          = backoff.New(time.Second, a.set.MaxBackoff)
		failingSince   time.Time
		consecutive404 int
	)
	for ctx.Err() == nil {
		if a.capsMissing() && time.Since(a.lastCapsCheck) >= a.set.CapsRetryInterval {
			if a.detectCapabilities(ctx) {
				registered = false // re-register to announce the new capabilities
			}
		}

		var err error
		if !registered {
			if err = a.register(ctx); err == nil {
				registered = true
			}
		}
		if err == nil {
			if ferr := a.flushOutbox(ctx); ferr != nil {
				a.log.Debug("result delivery deferred", "error", ferr)
			}
			var resp *protocol.SyncResponse
			if resp, err = a.sync(ctx); err == nil {
				consecutive404 = 0
				a.handleSyncResponse(resp)
			} else if orchestrator.IsNotRegistered(err) {
				registered = false
				consecutive404++
				a.log.Info("orchestrator does not know this worker (it probably restarted); registering again")
				if consecutive404 < 3 {
					continue // re-register right away
				}
			}
		}
		if ctx.Err() != nil {
			return
		}

		wait := a.syncInterval()
		if err != nil {
			wait = retry.Next()
			if failingSince.IsZero() {
				failingSince = time.Now()
				a.logRequestError("cannot reach the orchestrator; will keep retrying", err)
			} else {
				a.log.Debug("orchestrator still unreachable", "error", err, "retry_in", wait.Round(time.Millisecond))
			}
		} else {
			if !failingSince.IsZero() {
				a.log.Info("connection to the orchestrator restored", "after", time.Since(failingSince).Round(time.Second))
				failingSince = time.Time{}
			}
			retry.Reset()
		}

		t := time.NewTimer(backoff.Jitter(wait, 0.1))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-a.wake:
			t.Stop()
		}
	}
}

func (a *Agent) logRequestError(msg string, err error) {
	if orchestrator.IsAuth(err) {
		a.log.Error(msg+" (authentication rejected: check auth_token on both sides)", "error", err)
		return
	}
	a.log.Warn(msg, "error", err)
}

// poke wakes the control loop without blocking.
func (a *Agent) poke() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *Agent) syncInterval() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.interval
}

func (a *Agent) capsMissing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.caps == nil
}

// detectCapabilities probes ffmpeg; it reports whether capabilities are now known.
func (a *Agent) detectCapabilities(ctx context.Context) bool {
	a.lastCapsCheck = time.Now()
	caps, err := a.env.DetectCapabilities(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Error("ffmpeg is not usable; install it or set ffmpeg_path (retrying every minute)", "error", err)
		}
		return false
	}
	tr := a.env.NewTranscoder(caps)
	a.mu.Lock()
	a.caps, a.tr = caps, tr
	a.mu.Unlock()
	a.log.Info("encoders verified", "ffmpeg", caps.FFmpegVersion, "encoders", caps.Encoders, "hw_accels", caps.HWAccels)
	return true
}

func (a *Agent) register(ctx context.Context) error {
	a.mu.Lock()
	caps := a.caps
	a.mu.Unlock()

	info := a.env.Info
	req := protocol.RegisterRequest{WorkerID: a.set.WorkerID, Capabilities: []string{}, Info: info}
	if caps != nil {
		req.Capabilities = caps.Tags
		req.Info.FFmpegVersion = caps.FFmpegVersion
		req.Info.Encoders = caps.Encoders
		req.Info.HWAccels = caps.HWAccels
	}
	rctx, cancel := context.WithTimeout(ctx, a.set.RequestTimeout)
	defer cancel()
	resp, err := a.env.Client.Register(rctx, req)
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if resp != nil && resp.SyncIntervalSec > 0 {
		d := min(max(time.Duration(resp.SyncIntervalSec)*time.Second, time.Second), 5*time.Minute)
		a.mu.Lock()
		a.interval = d
		a.mu.Unlock()
	}
	a.log.Info("registered with the orchestrator", "worker_id", a.set.WorkerID, "sync_interval", a.syncInterval())
	return nil
}

// flushOutbox delivers queued results oldest-first. It stops at the first
// retryable failure (the orchestrator is probably unreachable) and returns it.
func (a *Agent) flushOutbox(ctx context.Context) error {
	pending, err := a.env.Store.PendingResults()
	if err != nil {
		return fmt.Errorf("read outbox: %w", err)
	}
	for _, p := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		rctx, cancel := context.WithTimeout(ctx, a.set.RequestTimeout)
		err := a.env.Client.Finalize(rctx, p.JobID, p.Request)
		cancel()
		switch {
		case err == nil:
			if aerr := a.env.Store.AckResult(p.JobID); aerr != nil {
				a.log.Error("result delivered but could not be removed from the outbox", "job_id", p.JobID, "error", aerr)
			}
			a.log.Info("result delivered", "job_id", p.JobID, "status", p.Request.Status, "attempts", p.Attempts+1)
		case orchestrator.IsPermanent(err) || orchestrator.IsJobGone(err):
			_ = a.env.Store.AckResult(p.JobID)
			a.log.Warn("orchestrator rejected the result; dropping it", "job_id", p.JobID, "status", p.Request.Status, "error", err)
		default:
			p.Attempts++
			p.LastError = err.Error()
			if eerr := a.env.Store.EnqueueResult(p); eerr != nil {
				a.log.Debug("could not update outbox entry", "job_id", p.JobID, "error", eerr)
			}
			return fmt.Errorf("deliver result for %s: %w", p.JobID, err)
		}
	}
	return nil
}

func (a *Agent) sync(ctx context.Context) (*protocol.SyncResponse, error) {
	req := a.buildSyncRequest(ctx)
	rctx, cancel := context.WithTimeout(ctx, a.set.RequestTimeout)
	defer cancel()
	resp, err := a.env.Client.Sync(rctx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		resp = &protocol.SyncResponse{}
	}
	return resp, nil
}

// buildSyncRequest decides what to tell the orchestrator about ourselves.
func (a *Agent) buildSyncRequest(ctx context.Context) protocol.SyncRequest {
	stats, err := a.env.SampleStats(ctx)
	if err != nil {
		a.log.Debug("could not sample host load", "error", err)
	}
	a.mu.Lock()
	job, caps, shutting, jobEndedAt, interval := a.job, a.caps, a.shutting, a.jobEndedAt, a.interval
	a.mu.Unlock()

	req := protocol.SyncRequest{WorkerID: a.set.WorkerID, Status: protocol.StatusBusy, HardwareStats: stats}
	if job != nil {
		req.CurrentJobID = job.id
		req.CurrentJobProgress = round1(job.getProgress().Percent)
	}
	switch {
	case shutting:
		req.StatusReason = protocol.ReasonShuttingDown
	case job != nil:
		req.StatusReason = protocol.ReasonTranscoding
	default:
		// A finished job whose result has not been delivered yet is still
		// "ours": keep reporting it so the orchestrator neither requeues it
		// (thinking it was lost) nor assigns us more work.
		if id := a.newestPendingResult(); id != "" {
			req.CurrentJobID = id
			req.CurrentJobProgress = 100
			req.StatusReason = protocol.ReasonTranscoding
			break
		}
		switch {
		case caps == nil:
			req.StatusReason = protocol.ReasonFFmpegUnavailable
		case a.checkNAS(ctx) != nil:
			req.StatusReason = protocol.ReasonNASUnavailable
		case stats.IsBusy && time.Since(jobEndedAt) > 2*interval:
			// (Right after a job, the load sample still includes our own ffmpeg.)
			req.StatusReason = protocol.ReasonSystemBusy
		default:
			req.Status = protocol.StatusIdle
		}
	}
	return req
}

// newestPendingResult returns the job id of the most recent undelivered result.
func (a *Agent) newestPendingResult() string {
	pending, err := a.env.Store.PendingResults()
	if err != nil || len(pending) == 0 {
		return ""
	}
	return pending[len(pending)-1].JobID
}

// checkNAS verifies the share is reachable (at most once per
// NASCheckInterval, while healthy) and writable (once per
// NASWriteCheckInterval). An unhealthy share is re-checked on every sync so
// the worker comes back as soon as it does. It logs transitions only.
func (a *Agent) checkNAS(ctx context.Context) error {
	if a.env.CheckNAS == nil {
		return nil
	}
	if a.nasErr == nil && !a.lastNASCheck.IsZero() && time.Since(a.lastNASCheck) < a.set.NASCheckInterval {
		return nil
	}
	write := a.lastNASWrite.IsZero() || time.Since(a.lastNASWrite) >= a.set.NASWriteCheckInterval
	err := a.env.CheckNAS(ctx, write)
	a.lastNASCheck = time.Now()
	if err == nil && write {
		a.lastNASWrite = time.Now()
	}
	switch {
	case err != nil && a.nasErr == nil:
		a.log.Warn("NAS share is not available; not accepting jobs until it is back", "error", err)
	case err == nil && a.nasErr != nil:
		a.log.Info("NAS share is available again")
	}
	a.nasErr = err
	return err
}

func (a *Agent) handleSyncResponse(resp *protocol.SyncResponse) {
	if resp.CancelJobID != "" {
		a.cancelJob(resp.CancelJobID, errCancelledByOrchestrator)
	}
	if resp.AssignedJob != nil {
		a.accept(resp.AssignedJob)
	}
}

func (a *Agent) cancelJob(jobID string, cause error) {
	a.mu.Lock()
	job := a.job
	a.mu.Unlock()
	if job != nil && job.id == jobID {
		a.log.Warn("aborting job", "job_id", jobID, "reason", cause)
		job.cancel(cause)
	}
}

// ===== Jobs =====

// accept starts an assigned job, or answers why it cannot run here.
func (a *Agent) accept(job *protocol.Job) {
	log := a.log.With("job_id", job.JobID)
	if err := protocol.ValidateJobID(job.JobID); err != nil {
		// Cannot be stored in the outbox (the id is not a safe file name):
		// answer directly, best effort.
		log.Error("orchestrator sent a job with an invalid id", "error", err)
		ctx, cancel := context.WithTimeout(context.Background(), a.set.RequestTimeout)
		defer cancel()
		_ = a.env.Client.Finalize(ctx, job.JobID, a.failedResult(job.AttemptID, false, err.Error(), 0))
		return
	}

	a.mu.Lock()
	running, shutting, caps, tr, jobsCtx := a.job, a.shutting, a.caps, a.tr, a.jobsCtx
	a.mu.Unlock()

	switch {
	case running != nil && running.id == job.JobID:
		log.Debug("duplicate assignment of the running job ignored")
		return
	case running != nil:
		log.Warn("rejecting job: already busy", "running_job_id", running.id)
		a.reject(job, true, "worker is busy with job "+running.id)
		return
	case shutting:
		a.reject(job, true, errShuttingDown.Error())
		return
	}
	if has, _ := a.env.Store.HasPendingResult(job.JobID); has {
		log.Info("job already finished here; re-delivering its result instead of transcoding again")
		a.poke()
		return
	}
	if caps == nil {
		a.reject(job, true, "ffmpeg is not usable on this worker")
		return
	}
	resolved, err := a.env.Resolve(job)
	if err != nil {
		log.Error("job rejected", "error", err)
		a.reject(job, media.IsRetryable(err), err.Error())
		return
	}

	ctx, cancel := context.WithCancelCause(jobsCtx)
	rj := &runningJob{id: job.JobID, attempt: job.AttemptID, ctx: ctx, cancel: cancel, finished: make(chan struct{})}
	a.mu.Lock()
	a.job = rj
	a.mu.Unlock()
	a.jobWG.Add(1)
	log.Info("job accepted", "input", job.Input.SourceURL, "renditions", len(resolved.Renditions))
	go a.runJob(rj, resolved, tr)
}

// reject queues a FAILED result for a job that will not run here.
func (a *Agent) reject(job *protocol.Job, retryable bool, msg string) {
	a.enqueue(job.JobID, a.failedResult(job.AttemptID, retryable, msg, 0))
	a.poke()
}

func (a *Agent) runJob(j *runningJob, rj *media.ResolvedJob, tr Transcoder) {
	defer a.jobWG.Done()
	log := a.log.With("job_id", j.id)
	start := time.Now()

	marker := store.ActiveJob{JobID: j.id, AttemptID: j.attempt, StartedAt: start, WorkDir: tr.WorkDir(j.id), DestDirs: rj.DestDirs()}
	if err := a.env.Store.SetActiveJob(marker); err != nil {
		log.Warn("could not write the crash-recovery marker", "error", err)
	}

	reporterDone := make(chan struct{})
	go func() {
		defer close(reporterDone)
		a.reportProgress(j)
	}()

	releaseAwake := func() {}
	if a.env.KeepAwake != nil {
		releaseAwake = a.env.KeepAwake("transcoding job " + j.id)
	}
	res, err := tr.Run(j.ctx, rj, media.Hooks{
		OnProgress: j.setProgress,
		OnProcessStart: func(pid int) {
			marker.PID = pid
			if err := a.env.Store.SetActiveJob(marker); err != nil {
				log.Debug("could not record ffmpeg pid", "error", err)
			}
		},
	})
	releaseAwake()
	close(j.finished)
	<-reporterDone
	elapsed := time.Since(start)

	var result *protocol.FinalizeRequest
	cause := context.Cause(j.ctx)
	switch {
	case err == nil:
		r := a.completedResult(j.attempt, res, elapsed)
		result = &r
		log.Info("job completed", "took", elapsed.Round(100*time.Millisecond), "manifest", res.ManifestURL, "fallback", res.FallbackUsed)
	case errors.Is(cause, errCancelledByOrchestrator), errors.Is(cause, errJobGone):
		log.Info("job aborted", "reason", cause)
	case errors.Is(cause, errShuttingDown):
		r := a.failedResult(j.attempt, true, errShuttingDown.Error(), elapsed)
		result = &r
		log.Info("job interrupted by shutdown; the orchestrator will reschedule it")
	default:
		r := a.failedResult(j.attempt, media.IsRetryable(err), err.Error(), elapsed)
		result = &r
		log.Error("job failed", "error", err, "retryable", r.Retryable, "took", elapsed.Round(time.Second))
	}
	if err != nil && a.env.RemoveLeftovers != nil {
		if rerr := a.env.RemoveLeftovers(marker.DestDirs, j.id); rerr != nil {
			log.Warn("could not remove staging leftovers on the NAS", "error", rerr)
		}
	}
	// Order matters: queue the result, THEN clear the marker and the running
	// job, so that at every instant either the job, the marker or the queued
	// result accounts for it (crash safety and correct sync reporting).
	if result != nil {
		a.enqueue(j.id, *result)
	}
	if cerr := a.env.Store.ClearActiveJob(); cerr != nil {
		log.Warn("could not clear the crash-recovery marker", "error", cerr)
	}
	a.mu.Lock()
	a.job = nil
	a.jobEndedAt = time.Now()
	a.mu.Unlock()
	j.cancel(nil)
	a.poke()
}

// enqueue persists a result. If the disk refuses, it tries to deliver it
// directly so the work is not silently lost.
func (a *Agent) enqueue(jobID string, req protocol.FinalizeRequest) {
	err := a.env.Store.EnqueueResult(store.PendingResult{JobID: jobID, Request: req, CreatedAt: time.Now()})
	if err == nil {
		return
	}
	a.log.Error("could not save the job result locally; delivering it directly", "job_id", jobID, "error", err)
	ctx, cancel := context.WithTimeout(context.Background(), a.set.RequestTimeout)
	defer cancel()
	if ferr := a.env.Client.Finalize(ctx, jobID, req); ferr != nil {
		a.log.Error("job result lost: could neither save nor deliver it", "job_id", jobID, "error", ferr)
	}
}

// reportProgress PATCHes progress while the job runs. A 409/410 means the
// orchestrator gave the job to someone else: stop wasting the CPU.
func (a *Agent) reportProgress(j *runningJob) {
	t := time.NewTicker(a.set.ProgressInterval)
	defer t.Stop()
	last := -1.0
	for {
		select {
		case <-j.finished:
			return
		case <-j.ctx.Done():
			return
		case <-t.C:
		}
		p := j.getProgress()
		pct := round1(p.Percent)
		if pct == last {
			continue
		}
		last = pct
		req := protocol.JobUpdateRequest{
			WorkerID:   a.set.WorkerID,
			AttemptID:  j.attempt,
			Status:     protocol.JobProcessing,
			Progress:   pct,
			CurrentFPS: round1(p.FPS),
			Speed:      round1(p.Speed),
			ETASec:     int(p.ETA.Seconds()),
		}
		ctx, cancel := context.WithTimeout(j.ctx, a.set.RequestTimeout)
		err := a.env.Client.UpdateJob(ctx, j.id, req)
		cancel()
		switch {
		case err == nil:
		case orchestrator.IsJobGone(err):
			j.cancel(errJobGone)
			return
		default:
			a.log.Debug("progress update failed", "job_id", j.id, "error", err)
		}
	}
}

func (a *Agent) completedResult(attempt string, res *media.Result, elapsed time.Duration) protocol.FinalizeRequest {
	return protocol.FinalizeRequest{
		WorkerID:    a.set.WorkerID,
		AttemptID:   attempt,
		Status:      protocol.JobCompleted,
		ManifestURL: res.ManifestURL,
		Renditions:  res.Renditions,
		Metrics: protocol.JobMetrics{
			TotalTimeMS:     elapsed.Milliseconds(),
			TranscodeTimeMS: res.TranscodeTime.Milliseconds(),
			PublishTimeMS:   res.PublishTime.Milliseconds(),
			OutputBytes:     res.OutputBytes,
			FallbackUsed:    res.FallbackUsed,
		},
	}
}

func (a *Agent) failedResult(attempt string, retryable bool, msg string, elapsed time.Duration) protocol.FinalizeRequest {
	if len(msg) > maxErrorMsg {
		msg = msg[:maxErrorMsg] + "…"
	}
	return protocol.FinalizeRequest{
		WorkerID:  a.set.WorkerID,
		AttemptID: attempt,
		Status:    protocol.JobFailed,
		ErrorMsg:  msg,
		Retryable: retryable,
		Metrics:   protocol.JobMetrics{TotalTimeMS: elapsed.Milliseconds()},
	}
}

// ===== Crash recovery =====

// recoverFromCrash handles a job that was running when the previous process
// died (crash, kill -9, power cut): kill its orphaned ffmpeg, undo partial
// publication, and tell the orchestrator it failed (retryable) so it is
// rescheduled now instead of after a lease timeout.
func (a *Agent) recoverFromCrash() {
	aj, err := a.env.Store.ActiveJob()
	if err != nil {
		a.log.Warn("could not read the crash-recovery marker", "error", err)
		return
	}
	if aj == nil {
		return
	}
	log := a.log.With("job_id", aj.JobID)
	log.Warn("the previous run stopped in the middle of a job (crash or power loss); cleaning up")
	if aj.PID > 0 && aj.WorkDir != "" && a.env.KillOrphan != nil {
		if killed, err := a.env.KillOrphan(aj.PID, aj.WorkDir); err != nil {
			log.Warn("could not check for an orphaned ffmpeg", "pid", aj.PID, "error", err)
		} else if killed {
			log.Warn("killed orphaned ffmpeg", "pid", aj.PID)
		}
	}
	if len(aj.DestDirs) > 0 && a.env.RemoveLeftovers != nil {
		if err := a.env.RemoveLeftovers(aj.DestDirs, aj.JobID); err != nil {
			log.Warn("could not remove staging leftovers on the NAS", "error", err)
		}
	}
	if has, _ := a.env.Store.HasPendingResult(aj.JobID); !has {
		a.enqueue(aj.JobID, a.failedResult(aj.AttemptID, true, "worker restarted while transcoding (crash or power loss)", time.Since(aj.StartedAt)))
	}
	if err := a.env.Store.ClearActiveJob(); err != nil {
		log.Warn("could not clear the crash-recovery marker", "error", err)
	}
}

func round1(f float64) float64 {
	return float64(int64(f*10+0.5)) / 10
}
