// Package protocol defines the HTTP/JSON contract between transcode workers and
// the orchestrator (typically the NAS). It has no dependencies outside the
// standard library so an orchestrator written in Go can import it directly:
//
//	import "github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
//
// # Conversation
//
//  1. Worker -> POST PathRegister   (RegisterRequest)   once at startup and after
//     the orchestrator forgets it.
//  2. Worker -> POST PathSync       (SyncRequest)       every sync interval. The
//     response may carry a job (SyncResponse.AssignedJob). Sync doubles as the
//     heartbeat and as the job lease renewal while a job is running.
//  3. Worker -> PATCH JobPath(id)   (JobUpdateRequest)  best-effort progress.
//  4. Worker -> POST FinalizePath(id) (FinalizeRequest) exactly once per attempt
//     from the worker's point of view, but it may be DELIVERED MORE THAN ONCE
//     (results are persisted and retried until acknowledged), so the
//     orchestrator must treat finalize as idempotent.
//
// # Status codes the worker understands
//
//	Sync       404               -> worker re-registers, then syncs again.
//	JobPath    409 or 410        -> job is no longer this worker's: abort it locally.
//	JobPath    404               -> ignored (orchestrator may have restarted); keep going.
//	Finalize   2xx               -> result acknowledged, removed from the outbox.
//	Finalize   409/410/404/400   -> permanently rejected, removed from the outbox (logged).
//	Any        5xx/408/429/network -> retried with exponential backoff.
//	Any        401/403           -> auth problem: logged loudly, retried slowly.
//
// # Orchestrator responsibilities (the worker relies on these)
//
//   - Reconcile on every sync: if you believe worker W holds job J but W's sync
//     reports a different (or empty) CurrentJobID, J was lost in transit (for
//     example the sync response carrying it was dropped): requeue J.
//   - Lease: if a worker holding a job stops syncing for a few intervals
//     (3x is a good default), requeue the job.
//   - Only assign jobs to workers reporting StatusIdle.
//   - Treat FinalizeRequest as idempotent and ignore results from workers that
//     are no longer the job's assignee (answer 409). Stamping each assignment
//     with Job.AttemptID makes this exact: results echo it.
//   - Retryable=true failures should be requeued; Retryable=false failures are
//     problems with the job itself (missing input, invalid spec) and retrying
//     on another worker will not help.
package protocol

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Version is the protocol revision spoken by this package. It is sent on every
// request in the HeaderProtocolVersion header.
const Version = 1

// HTTP headers sent by the worker on every request.
const (
	HeaderWorkerID        = "X-Worker-ID"
	HeaderProtocolVersion = "X-Protocol-Version"
	// Authorization: Bearer <token> is sent when the worker has an auth_token configured.
)

// Endpoint paths.
const (
	PathRegister = "/api/v1/workers/register"
	PathSync     = "/api/v1/workers/sync"
	pathJobs     = "/api/v1/jobs/"
)

// JobPath is the progress endpoint for a job (PATCH).
func JobPath(jobID string) string { return pathJobs + url.PathEscape(jobID) }

// FinalizePath is the completion endpoint for a job (POST).
func FinalizePath(jobID string) string { return JobPath(jobID) + "/finalize" }

// jobIDPattern keeps job IDs safe to use as file and directory names on every OS.
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateJobID rejects IDs that could escape a directory or are not portable
// file names (including Windows device names such as CON or NUL, which would
// open a device instead of a file even with an extension: "nul.json").
func ValidateJobID(id string) error {
	if !jobIDPattern.MatchString(id) {
		return errors.New("invalid job_id: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
	}
	base, _, _ := strings.Cut(id, ".")
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return errors.New("invalid job_id: reserved device name on Windows")
	}
	return nil
}

// ===== Registration =====

// RegisterRequest declares a worker and what it can do.
type RegisterRequest struct {
	WorkerID string `json:"worker_id"`
	// Capabilities is a flat list of tags kept for simple schedulers, e.g.
	// ["h264", "hevc", "libx264", "h264_nvenc", "nvenc", "720p", "1080p", "4k"].
	// Only encoders that were verified to actually work on this machine appear.
	Capabilities []string   `json:"capabilities"`
	Info         WorkerInfo `json:"info"`
}

// WorkerInfo is descriptive host information, useful for dashboards and smarter scheduling.
type WorkerInfo struct {
	Version       string   `json:"version"`        // worker build version
	OS            string   `json:"os"`             // runtime.GOOS
	Arch          string   `json:"arch"`           // runtime.GOARCH
	Hostname      string   `json:"hostname"`       //
	CPUCores      int      `json:"cpu_cores"`      // logical cores
	RAMTotalMB    uint64   `json:"ram_total_mb"`   //
	FFmpegVersion string   `json:"ffmpeg_version"` // e.g. "7.1"
	Encoders      []string `json:"encoders"`       // verified video encoders, e.g. ["libx264","h264_nvenc"]
	HWAccels      []string `json:"hw_accels"`      // verified acceleration families, e.g. ["nvenc"]
}

// RegisterResponse is optional; an empty body is fine.
type RegisterResponse struct {
	// SyncIntervalSec, when > 0, overrides the worker's configured sync interval.
	SyncIntervalSec int `json:"sync_interval_sec,omitempty"`
}

// ===== Sync (heartbeat + lease renewal + job assignment) =====

// WorkerStatus is the coarse scheduling state of a worker.
type WorkerStatus string

const (
	StatusIdle WorkerStatus = "IDLE" // ready to accept a job
	StatusBusy WorkerStatus = "BUSY" // do not assign; see StatusReason
)

// StatusReason explains a BUSY (or degraded) status. Informational.
type StatusReason string

const (
	ReasonNone              StatusReason = ""
	ReasonTranscoding       StatusReason = "transcoding"        // running CurrentJobID
	ReasonSystemBusy        StatusReason = "system_busy"        // someone is using the PC (CPU/RAM above thresholds)
	ReasonNASUnavailable    StatusReason = "nas_unavailable"    // the NAS share is not reachable from this worker
	ReasonFFmpegUnavailable StatusReason = "ffmpeg_unavailable" // ffmpeg missing or broken
	ReasonShuttingDown      StatusReason = "shutting_down"      // stopping; will go away soon
)

// SyncRequest is sent every sync interval.
type SyncRequest struct {
	WorkerID      string        `json:"worker_id"`
	Status        WorkerStatus  `json:"status"`
	StatusReason  StatusReason  `json:"status_reason,omitempty"`
	HardwareStats HardwareStats `json:"hardware_stats"`
	// CurrentJobID is set while a job is running. It renews the job's lease.
	CurrentJobID string `json:"current_job_id,omitempty"`
	// CurrentJobProgress is 0-100 while a job is running.
	CurrentJobProgress float64 `json:"current_job_progress,omitempty"`
}

// HardwareStats is a point-in-time host load sample.
type HardwareStats struct {
	CPUPercent float64 `json:"cpu_percent"` // 0-100, whole machine
	RAMPercent float64 `json:"ram_percent"` // 0-100, whole machine
	IsBusy     bool    `json:"is_busy"`     // above the worker's configured thresholds
}

// SyncResponse is the orchestrator's answer to a sync.
type SyncResponse struct {
	Ack bool `json:"ack"`
	// AssignedJob is only honoured when the worker reported StatusIdle.
	AssignedJob *Job `json:"assigned_job,omitempty"`
	// CancelJobID asks the worker to abort that job if it is running it
	// (no finalize is sent for a cancelled job).
	CancelJobID string `json:"cancel_job_id,omitempty"`
}

// ===== Job specification =====

// Job is a transcoding job. All paths are relative to the NAS share root and
// use forward slashes (a leading "/" is tolerated and ignored), so the same
// job works on Linux, macOS and Windows workers whatever their mount point.
type Job struct {
	// JobID must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ (it is used in file names).
	JobID string `json:"job_id"`
	// AttemptID optionally identifies this assignment of the job (e.g.
	// "job-42#3"). The worker echoes it in progress and finalize requests, so
	// the orchestrator can tell a late result of an earlier attempt from the
	// current one. Recommended; any opaque string up to 128 bytes.
	AttemptID string `json:"attempt_id,omitempty"`
	MovieID   string `json:"movie_id,omitempty"`
	Input     Input  `json:"input"`
	// OutputBase is where the master playlist is written. When empty it
	// defaults to the deepest common parent directory of all outputs.
	OutputBase  string      `json:"output_base,omitempty"`
	Outputs     []Output    `json:"outputs"`
	HLSSettings HLSSettings `json:"hls_settings"`
	AudioConfig AudioConfig `json:"audio_config,omitempty"`
}

// Input is the source media.
type Input struct {
	SourceURL string `json:"source_url"` // share-relative path to the raw file
	Format    string `json:"format,omitempty"`
}

// Output is one HLS rendition.
type Output struct {
	// Resolution: "2160p"/"4k", "1440p", "1080p", "720p", "480p", "360p", "240p",
	// or "source" (keep the source size). The worker never upscales.
	Resolution string `json:"resolution"`
	// Bitrate is the target video bitrate, e.g. "2500k" or "5M".
	Bitrate string `json:"bitrate"`
	// Codec is either a codec family ("h264", "hevc") — the worker picks its best
	// verified encoder, hardware first — or a specific ffmpeg encoder
	// ("h264_nvenc", "libx264"). A specific encoder the worker cannot use is
	// replaced by the best one of the same family when fallback is enabled.
	Codec string `json:"codec"`
	// DestPath is the share-relative directory for this rendition's playlist
	// (index.m3u8) and segments. Must be unique per output.
	DestPath     string `json:"dest_path"`
	AudioCodec   string `json:"audio_codec,omitempty"`   // overrides AudioConfig.Codec
	AudioBitrate string `json:"audio_bitrate,omitempty"` // overrides AudioConfig.Bitrate
}

// HLSSettings controls segmentation.
type HLSSettings struct {
	// MasterPlaylistName is the master playlist file name in OutputBase. Default "master.m3u8".
	MasterPlaylistName string `json:"master_playlist_name,omitempty"`
	// SegmentTime is the target segment length in seconds (1-60). Default 6.
	SegmentTime int `json:"segment_time,omitempty"`
	// SegmentType is "mpegts" (default, most compatible) or "fmp4".
	SegmentType string `json:"segment_type,omitempty"`
}

// AudioConfig is the job-wide audio default.
type AudioConfig struct {
	Codec    string `json:"codec,omitempty"`    // default "aac"
	Bitrate  string `json:"bitrate,omitempty"`  // default "128k"
	Channels int    `json:"channels,omitempty"` // default 2 (stereo downmix, web friendly); -1 keeps source layout
}

// Defaults applied by the worker when a field is empty.
const (
	DefaultSegmentTime        = 6
	DefaultMasterPlaylistName = "master.m3u8"
	DefaultSegmentType        = "mpegts"
	DefaultAudioCodec         = "aac"
	DefaultAudioBitrate       = "128k"
	DefaultAudioChannels      = 2
	// RenditionPlaylistName is the playlist file written in every Output.DestPath.
	RenditionPlaylistName = "index.m3u8"
)

// SegmentTimeOrDefault returns the effective segment length in seconds.
func (j *Job) SegmentTimeOrDefault() int {
	if j.HLSSettings.SegmentTime > 0 {
		return j.HLSSettings.SegmentTime
	}
	return DefaultSegmentTime
}

// MasterPlaylistNameOrDefault returns the effective master playlist name.
func (j *Job) MasterPlaylistNameOrDefault() string {
	if j.HLSSettings.MasterPlaylistName != "" {
		return j.HLSSettings.MasterPlaylistName
	}
	return DefaultMasterPlaylistName
}

// SegmentTypeOrDefault returns "mpegts" or "fmp4".
func (j *Job) SegmentTypeOrDefault() string {
	if j.HLSSettings.SegmentType != "" {
		return j.HLSSettings.SegmentType
	}
	return DefaultSegmentType
}

// AudioCodecFor returns the effective audio codec for an output.
func (j *Job) AudioCodecFor(o *Output) string {
	if o != nil && o.AudioCodec != "" {
		return o.AudioCodec
	}
	if j.AudioConfig.Codec != "" {
		return j.AudioConfig.Codec
	}
	return DefaultAudioCodec
}

// AudioBitrateFor returns the effective audio bitrate for an output.
func (j *Job) AudioBitrateFor(o *Output) string {
	if o != nil && o.AudioBitrate != "" {
		return o.AudioBitrate
	}
	if j.AudioConfig.Bitrate != "" {
		return j.AudioConfig.Bitrate
	}
	return DefaultAudioBitrate
}

// AudioChannelsOrDefault returns the channel count (-1 = keep source layout).
func (j *Job) AudioChannelsOrDefault() int {
	if j.AudioConfig.Channels != 0 {
		return j.AudioConfig.Channels
	}
	return DefaultAudioChannels
}

// ===== Progress =====

// Job lifecycle states reported by the worker.
const (
	JobProcessing = "PROCESSING"
	JobCompleted  = "COMPLETED"
	JobFailed     = "FAILED"
)

// JobUpdateRequest is a best-effort progress report (PATCH JobPath).
type JobUpdateRequest struct {
	WorkerID   string  `json:"worker_id"`
	AttemptID  string  `json:"attempt_id,omitempty"`  // echoed from Job.AttemptID
	Status     string  `json:"status"`                // JobProcessing
	Progress   float64 `json:"progress"`              // 0-100
	CurrentFPS float64 `json:"current_fps,omitempty"` // frames per second being processed
	Speed      float64 `json:"speed,omitempty"`       // media seconds per wall second (1.0 = realtime)
	ETASec     int     `json:"eta_sec,omitempty"`     // estimated seconds remaining
}

// ===== Completion =====

// FinalizeRequest reports the end of a job attempt (POST FinalizePath).
type FinalizeRequest struct {
	WorkerID  string `json:"worker_id"`
	AttemptID string `json:"attempt_id,omitempty"` // echoed from Job.AttemptID
	Status    string `json:"status"`               // JobCompleted or JobFailed
	// ManifestURL is the share-relative URL of the master playlist, e.g.
	// "/processed/movie/master.m3u8" (always forward slashes, leading slash).
	ManifestURL string            `json:"manifest_url,omitempty"`
	Renditions  []RenditionResult `json:"renditions,omitempty"`
	ErrorMsg    string            `json:"error_msg,omitempty"`
	// Retryable marks failures caused by the environment (interrupted, NAS
	// hiccup, worker shutting down, encoder crash) rather than the job itself.
	Retryable bool       `json:"retryable,omitempty"`
	Metrics   JobMetrics `json:"metrics"`
}

// RenditionResult describes one produced rendition.
type RenditionResult struct {
	Resolution  string `json:"resolution"`
	PlaylistURL string `json:"playlist_url"` // share-relative, e.g. "/processed/movie/720p/index.m3u8"
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Bandwidth   int    `json:"bandwidth,omitempty"` // bits per second (video+audio), as in the master playlist
	Encoder     string `json:"encoder"`             // ffmpeg encoder actually used
}

// JobMetrics are timings and sizes for observability.
type JobMetrics struct {
	TotalTimeMS     int64 `json:"total_time_ms"`
	TranscodeTimeMS int64 `json:"transcode_time_ms,omitempty"`
	PublishTimeMS   int64 `json:"publish_time_ms,omitempty"`
	OutputBytes     int64 `json:"output_bytes,omitempty"`
	// FallbackUsed is true when a requested hardware encoder was replaced
	// (unavailable at assignment, or crashed and the job was retried in software).
	FallbackUsed bool `json:"fallback_used,omitempty"`
}
