package fakeorch

import (
	"slices"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// JobState is the orchestrator-side lifecycle of a job.
type JobState string

// Job states. completed, failed and dead are terminal.
const (
	JobQueued    JobState = "queued"    // waiting for an idle worker
	JobAssigned  JobState = "assigned"  // handed to WorkerID; lease renewed by its syncs
	JobCompleted JobState = "completed" // a COMPLETED result was accepted
	JobFailed    JobState = "failed"    // a non-retryable FAILED result was accepted
	JobDead      JobState = "dead"      // gave up: too many failed attempts
)

// Terminal reports whether the job will never be assigned again.
func (s JobState) Terminal() bool {
	return s == JobCompleted || s == JobFailed || s == JobDead
}

// EventType classifies an entry in a job's history.
type EventType string

// Job history event types.
const (
	EvEnqueued          EventType = "enqueued"
	EvAssigned          EventType = "assigned"     // Attempt = assignment number
	EvAcknowledged      EventType = "acknowledged" // the worker reported running it (sync or progress)
	EvProgress          EventType = "progress"     // recorded on every 10% step
	EvCompleted         EventType = "completed"    // COMPLETED accepted
	EvFailed            EventType = "failed"       // FAILED accepted (Retryable says which kind)
	EvRequeued          EventType = "requeued"     // Detail = reason (see Reason* constants)
	EvDead              EventType = "dead"         // Detail = the reason of the last failure
	EvDuplicateFinalize EventType = "duplicate_finalize"
	EvStaleFinalize     EventType = "stale_finalize" // finalize from a worker that no longer holds the job (409)
	EvStaleProgress     EventType = "stale_progress" // progress from a worker that no longer holds the job (409)
	EvCancelSent        EventType = "cancel_sent"    // told a worker to abort the job
	EvViolation         EventType = "violation"      // see State.Violations
)

// Requeue reasons (Event.Detail of EvRequeued events, keys of Counters.Requeues).
const (
	ReasonLost                = "lost"                 // the assignee's sync reported another (or no) job
	ReasonLeaseExpired        = "lease_expired"        // the assignee stopped syncing for LeaseTimeout
	ReasonRetryableFailure    = "retryable_failure"    // FAILED with retryable=true
	ReasonOrchestratorRestart = "orchestrator_restart" // RestartAndLoseAssignments
	ReasonInvalidOutput       = "invalid_output"       // COMPLETED but the output on the NAS is broken
)

// Event is one entry of a job's history.
type Event struct {
	At        time.Time `json:"at"`
	Type      EventType `json:"type"`
	WorkerID  string    `json:"worker_id,omitempty"`
	Attempt   int       `json:"attempt,omitempty"` // assignment number the event belongs to
	Detail    string    `json:"detail,omitempty"`
	Progress  float64   `json:"progress,omitempty"`
	Retryable bool      `json:"retryable,omitempty"`
}

// Job is the orchestrator's view of a job.
type Job struct {
	ID    string       `json:"job_id"`
	Spec  protocol.Job `json:"spec"`
	State JobState     `json:"state"`
	// WorkerID is the assignee while assigned, and the worker whose result
	// made the job terminal afterwards.
	WorkerID string `json:"worker_id,omitempty"`
	// Assignments counts every hand-out, including ones lost in transit.
	Assignments int `json:"assignments"`
	// Attempts counts assignments a worker acknowledged (actually started).
	Attempts int `json:"attempts"`
	// Failures counts acknowledged attempts that ended without success
	// (failure, crash, expired lease). Orchestrator restarts do not count.
	// The job is declared dead when Failures reaches Options.MaxAttempts.
	Failures     int                       `json:"failures"`
	Acknowledged bool                      `json:"acknowledged"` // current assignment confirmed by the worker
	Progress     float64                   `json:"progress"`
	ManifestURL  string                    `json:"manifest_url,omitempty"`
	ErrorMsg     string                    `json:"error_msg,omitempty"`
	Result       *protocol.FinalizeRequest `json:"result,omitempty"` // last accepted finalize
	Note         string                    `json:"note,omitempty"`   // scheduling hint for humans
	CreatedAt    time.Time                 `json:"created_at"`
	UpdatedAt    time.Time                 `json:"updated_at"`
	AssignedAt   time.Time                 `json:"assigned_at,omitzero"`
	LeaseAt      time.Time                 `json:"lease_renewed_at,omitzero"`
	FinishedAt   time.Time                 `json:"finished_at,omitzero"`
	History      []Event                   `json:"history"`
}

// Worker is the orchestrator's view of a registered worker.
type Worker struct {
	ID                 string                 `json:"worker_id"`
	Capabilities       []string               `json:"capabilities"`
	Info               protocol.WorkerInfo    `json:"info"`
	RegisteredAt       time.Time              `json:"registered_at"`
	Registrations      int                    `json:"registrations"`
	LastSeen           time.Time              `json:"last_seen"`
	Syncs              int                    `json:"syncs"`
	Status             protocol.WorkerStatus  `json:"status"`
	StatusReason       protocol.StatusReason  `json:"status_reason,omitempty"`
	Stats              protocol.HardwareStats `json:"hardware_stats"`
	CurrentJobID       string                 `json:"current_job_id,omitempty"` // as reported by the worker
	CurrentJobProgress float64                `json:"current_job_progress,omitempty"`
	JobsCompleted      int                    `json:"jobs_completed"`
	JobsFailed         int                    `json:"jobs_failed"`
}

// Violation is a protocol or output-integrity breach detected by the fake.
// A correct worker never causes one; tests treat any violation as a failure.
type Violation struct {
	At       time.Time `json:"at"`
	Endpoint string    `json:"endpoint,omitempty"`
	WorkerID string    `json:"worker_id,omitempty"`
	JobID    string    `json:"job_id,omitempty"`
	Detail   string    `json:"detail"`
}

// Counters aggregate what happened since the server was created.
type Counters struct {
	Requests           map[string]int `json:"requests"` // by endpoint
	Unauthorized       int            `json:"unauthorized"`
	NotRegistered      int            `json:"not_registered"` // sync answered 404
	Registrations      int            `json:"registrations"`
	Assignments        int            `json:"assignments"`
	Requeues           map[string]int `json:"requeues"` // by reason
	Completed          int            `json:"completed"`
	FailedResults      int            `json:"failed_results"`
	DuplicateFinalizes int            `json:"duplicate_finalizes"`
	StaleFinalizes     int            `json:"stale_finalizes"`
	StaleProgress      int            `json:"stale_progress"`
	CancelsSent        int            `json:"cancels_sent"`
	Restarts           int            `json:"restarts"`
	RestartsLosing     int            `json:"restarts_losing_assignments"`
	Faults             map[string]int `json:"faults"` // "<endpoint>.<error|drop|latency>"
}

func newCounters() Counters {
	return Counters{
		Requests: map[string]int{},
		Requeues: map[string]int{},
		Faults:   map[string]int{},
	}
}

func (c Counters) clone() Counters {
	c.Requests = cloneMap(c.Requests)
	c.Requeues = cloneMap(c.Requeues)
	c.Faults = cloneMap(c.Faults)
	return c
}

func cloneMap(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// State is a deep-copied snapshot of the orchestrator.
type State struct {
	Now        time.Time   `json:"now"`
	Workers    []Worker    `json:"workers"` // sorted by ID
	Jobs       []Job       `json:"jobs"`    // in enqueue order
	Violations []Violation `json:"violations"`
	Counters   Counters    `json:"counters"`
}

// Job returns the job with the given id, or nil.
func (s State) Job(id string) *Job {
	for i := range s.Jobs {
		if s.Jobs[i].ID == id {
			return &s.Jobs[i]
		}
	}
	return nil
}

// Worker returns the registered worker with the given id, or nil.
func (s State) Worker(id string) *Worker {
	for i := range s.Workers {
		if s.Workers[i].ID == id {
			return &s.Workers[i]
		}
	}
	return nil
}

// AllTerminal reports whether every job is completed, failed or dead.
func (s State) AllTerminal() bool {
	for i := range s.Jobs {
		if !s.Jobs[i].State.Terminal() {
			return false
		}
	}
	return true
}

// CountByState returns the number of jobs in each state.
func (s State) CountByState() map[JobState]int {
	m := map[JobState]int{}
	for i := range s.Jobs {
		m[s.Jobs[i].State]++
	}
	return m
}

// JobHeldBy returns the job currently assigned to workerID, or nil.
func (s State) JobHeldBy(workerID string) *Job {
	for i := range s.Jobs {
		if s.Jobs[i].State == JobAssigned && s.Jobs[i].WorkerID == workerID {
			return &s.Jobs[i]
		}
	}
	return nil
}

func (j *Job) clone() Job {
	c := *j
	c.History = slices.Clone(j.History)
	c.Spec = cloneSpec(j.Spec)
	if j.Result != nil {
		r := *j.Result
		r.Renditions = slices.Clone(j.Result.Renditions)
		c.Result = &r
	}
	return c
}

func (w *Worker) clone() Worker {
	c := *w
	c.Capabilities = append(make([]string, 0, len(w.Capabilities)), w.Capabilities...)
	c.Info.Encoders = slices.Clone(w.Info.Encoders)
	c.Info.HWAccels = slices.Clone(w.Info.HWAccels)
	return c
}

func cloneSpec(j protocol.Job) protocol.Job {
	j.Outputs = slices.Clone(j.Outputs)
	return j
}
