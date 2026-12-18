// Package media is the transcoding pipeline: ffprobe, encoder capability
// detection, ffmpeg command construction, progress parsing, process control,
// master-playlist generation and atomic publication to the NAS.
//
// OWNER: agent A (media pipeline). The exported API below is the contract the
// agent runtime is written against: you may add, but do not rename/remove
// without telling the lead. Implementations live in the other files:
// resolve.go (validation, paths), caps.go (encoder detection/selection),
// plan.go (ffmpeg command), progress.go, probe.go, run.go (Transcoder),
// playlist.go, publish.go (atomic NAS publication), exec.go (helpers).
package media

import (
	"errors"
	"log/slog"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// ===== Errors =====

// JobError classifies a failure for FinalizeRequest.Retryable.
type JobError struct {
	Retryable bool   // environment problem (retry may succeed) vs job problem
	Msg       string // human-readable, safe to send to the orchestrator
	Err       error  // underlying cause (optional)
}

func (e *JobError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}
func (e *JobError) Unwrap() error { return e.Err }

// IsRetryable: JobError.Retryable when err is a *JobError; context
// cancellation/deadline -> true; any other error -> true (the orchestrator caps attempts).
func IsRetryable(err error) bool {
	var je *JobError
	if errors.As(err, &je) {
		return je.Retryable
	}
	return true
}

// ===== Capabilities =====

// Capabilities is what this machine can actually encode (verified, not just "listed").
type Capabilities struct {
	FFmpegVersion string   // e.g. "7.1.1"
	Encoders      []string // verified video encoders, e.g. ["libx264","libx265","h264_nvenc"]
	HWAccels      []string // verified families among nvenc,qsv,vaapi,videotoolbox,amf,v4l2m2m
	Tags          []string // flat compat list for protocol.RegisterRequest.Capabilities
}

// ProbeOptions controls DetectCapabilities.
type ProbeOptions struct {
	FFmpegPath  string
	VAAPIDevice string
	HWAccel     string        // config.HWAccel: auto | none | comma list of families
	Timeout     time.Duration // per test encode, default 15s
	Logger      *slog.Logger
}

// ===== Job resolution =====

// ResolvedJob is a validated job with absolute local paths.
type ResolvedJob struct {
	Job         *protocol.Job
	NASRoot     string // cleaned absolute NAS root
	InputPath   string // absolute
	OutputBase  string // absolute; master playlist directory
	MasterPath  string // absolute master playlist path
	SegmentTime int
	SegmentType string // "mpegts" | "fmp4"
	// AudioChannels is the output channel count (-1 keeps the source layout).
	AudioChannels int
	Renditions    []ResolvedOutput
}

// ResolvedOutput is one validated rendition.
type ResolvedOutput struct {
	Index        int
	Output       protocol.Output // as received
	DestDir      string          // absolute
	Resolution   string          // normalized label: "1080p", "4k", "source", ...
	TargetHeight int             // 0 = keep source size; for portrait sources it is the width
	Codec        string          // normalized: family "h264"/"hevc" or an encoder name
	VideoBitrate int             // bits/s
	AudioCodec   string          // normalized, allow-listed (aac, ac3, eac3)
	AudioBitrate int             // bits/s
}

// ===== Transcoding =====

// Options configures a Transcoder.
type Options struct {
	FFmpegPath       string
	FFprobePath      string
	TempDir          string // local scratch root; each job gets TempDir/<job_id>
	Priority         procutil.Priority
	MaxThreads       int
	X264Preset       string
	VAAPIDevice      string
	EncoderFallback  bool
	MinFreeDiskBytes uint64
	ProbeTimeout     time.Duration // ffprobe timeout, default 60s
	// StallTimeout: kill ffmpeg and fail (retryable) when progress has not
	// advanced for this long. 0 disables.
	StallTimeout time.Duration
	// DiskFree reports free bytes on the volume holding path (injected:
	// sysstats.DiskFreeBytes). nil skips the scratch-space check.
	DiskFree func(path string) (uint64, error)
	// WorkerID makes this worker's staging dirs on the NAS unique
	// (<dest>.staging-<job>.<worker>), so two workers that briefly hold the
	// same job (after a lease expiry) never write into the same directory.
	WorkerID string
	Logger   *slog.Logger
}

// Progress is a snapshot of the running encode.
type Progress struct {
	Percent float64       // 0-100 (0 when duration unknown)
	FPS     float64       //
	Speed   float64       // media seconds per wall second
	ETA     time.Duration // 0 when unknown
	OutTime time.Duration // media time encoded so far
}

// Hooks lets the caller observe a run. All optional; called from Run's goroutines.
type Hooks struct {
	OnProgress     func(Progress) // throttled to at most ~1 call/second
	OnProcessStart func(pid int)  // each time an ffmpeg process starts (record for orphan reaping)
}

// Result describes a successful, published job.
type Result struct {
	ManifestURL   string                     // share URL of the master playlist
	Renditions    []protocol.RenditionResult // share URLs, sizes, encoders
	FallbackUsed  bool
	OutputBytes   int64
	TranscodeTime time.Duration
	PublishTime   time.Duration
}

// Transcoder runs jobs. One job at a time per worker, but it holds no
// per-job state, so it is safe to reuse (and to call concurrently).
type Transcoder struct {
	opts  Options
	caps  *Capabilities
	log   *slog.Logger
	retry retryPolicy // NAS operation retries (shortened in tests)
}
