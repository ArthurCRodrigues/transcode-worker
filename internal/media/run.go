package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/procutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

const (
	defaultProbeTimeout = 60 * time.Second
	defaultX264Preset   = "veryfast"
	defaultVAAPIDevice  = "/dev/dri/renderD128"
	// scratchMarker is written into every scratch dir; CleanupOrphans only
	// deletes dirs that carry it, so a temp_dir pointed at the wrong place
	// (a home directory, say) can never be wiped.
	scratchMarker    = ".transcode-worker-scratch"
	progressInterval = time.Second
	stderrKeep       = 8 << 10
	maxProgressLine  = 4 << 10
)

// New creates a Transcoder. Zero Options fields get defaults: ffmpeg and
// ffprobe from PATH, TempDir <os temp>/transcode-worker, X264Preset
// "veryfast", ProbeTimeout 60s, VAAPIDevice /dev/dri/renderD128. A nil caps
// is treated as "no verified encoders".
func New(o Options, caps *Capabilities) *Transcoder {
	if o.FFmpegPath == "" {
		o.FFmpegPath = "ffmpeg"
	}
	if o.FFprobePath == "" {
		o.FFprobePath = "ffprobe"
	}
	if o.TempDir == "" {
		o.TempDir = filepath.Join(os.TempDir(), "transcode-worker")
	}
	o.TempDir = filepath.Clean(o.TempDir)
	if o.X264Preset == "" {
		o.X264Preset = defaultX264Preset
	}
	if o.VAAPIDevice == "" {
		o.VAAPIDevice = defaultVAAPIDevice
	}
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = defaultProbeTimeout
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if caps == nil {
		caps = &Capabilities{}
	}
	return &Transcoder{opts: o, caps: caps, log: log, retry: defaultRetry}
}

// WorkDir is the scratch directory Run uses for jobID.
// Only call it with an ID that passed protocol.ValidateJobID.
func (t *Transcoder) WorkDir(jobID string) string { return filepath.Join(t.opts.TempDir, jobID) }

// Run probes the input, checks scratch disk space, transcodes all renditions
// in ONE ffmpeg process (decode once, split, scale, encode each), retries once
// with software encoders if a hardware encoder fails (when fallback is
// enabled), writes the master playlist, and publishes atomically to the NAS
// (stage on the NAS next to each dest, then rename into place; never leaves a
// half-written rendition visible). The scratch dir is always removed before
// Run returns. Cancelling ctx kills ffmpeg (whole process tree) promptly.
//
// Errors are *JobError values; cancellation wraps ctx.Err() (errors.Is works).
func (t *Transcoder) Run(ctx context.Context, job *ResolvedJob, h Hooks) (*Result, error) {
	start := time.Now()
	if job == nil || job.Job == nil || len(job.Renditions) == 0 {
		return nil, badJob("job was not resolved")
	}
	jobID := job.Job.JobID
	if err := protocol.ValidateJobID(jobID); err != nil {
		return nil, badJob("%v", err)
	}
	log := t.log.With("job_id", jobID)

	// Cheap checks first: an impossible job fails before touching the NAS.
	res := &Result{}
	encoders := make([]string, len(job.Renditions))
	playlists := make([]string, len(job.Renditions))
	for i, r := range job.Renditions {
		enc, substituted, err := SelectEncoder(r.Codec, t.caps, t.opts.EncoderFallback)
		if err != nil {
			return nil, err
		}
		if substituted {
			log.Info("requested encoder unavailable, substituting", "requested", r.Codec, "encoder", enc)
			res.FallbackUsed = true
		}
		encoders[i] = enc
		playlists[i] = filepath.Join(r.DestDir, protocol.RenditionPlaylistName)
		if _, err := ShareURL(job.NASRoot, playlists[i]); err != nil {
			return nil, badJob("%v", err)
		}
	}
	if _, err := ShareURL(job.NASRoot, job.MasterPath); err != nil {
		return nil, badJob("%v", err)
	}

	work := t.WorkDir(jobID)
	if err := prepareWorkDir(work); err != nil {
		return nil, &JobError{Retryable: true, Msg: "cannot prepare scratch dir", Err: err}
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			log.Warn("could not remove scratch dir", "dir", work, "err", err)
		}
	}()

	info, err := t.probe(ctx, job.InputPath)
	if err != nil {
		return nil, err
	}
	log.Debug("probed input", "duration", info.Duration, "width", info.Width, "height", info.Height,
		"audio", info.HasAudio, "codec", info.VideoCodec, "pix_fmt", info.PixFmt, "interlaced", info.Interlaced)
	if err := t.checkDisk(log, job, info); err != nil {
		return nil, err
	}

	p := &plan{
		Input:         job.InputPath,
		SegmentTime:   job.SegmentTime,
		SegmentType:   job.SegmentType,
		HasAudio:      info.HasAudio,
		Deinterlace:   info.Interlaced,
		AudioChannels: job.AudioChannels,
		MaxThreads:    t.opts.MaxThreads,
		X264Preset:    t.opts.X264Preset,
		VAAPIDevice:   t.opts.VAAPIDevice,
	}
	for i, r := range job.Renditions {
		p.Renditions = append(p.Renditions, planRendition{
			Encoder:      encoders[i],
			TargetHeight: r.TargetHeight,
			VideoBitrate: r.VideoBitrate,
			AudioCodec:   r.AudioCodec,
			AudioBitrate: r.AudioBitrate,
			Dir:          filepath.Join(work, "r"+strconv.Itoa(i)),
		})
	}

	log.Info("transcode started", "input", job.InputPath, "renditions", len(p.Renditions), "encoders", encoders)
	err = t.transcode(ctx, log, p, info.Duration, h)
	if err != nil && t.opts.EncoderFallback && ctx.Err() == nil {
		if sw, ok := t.softwarePlan(p); ok {
			log.Warn("hardware encode failed, retrying once with software encoders", "err", err)
			res.FallbackUsed = true
			p = sw
			err = t.transcode(ctx, log, p, info.Duration, h)
		}
	}
	if err != nil {
		return nil, err
	}
	stats := make([]*renditionStats, len(p.Renditions))
	for i, r := range p.Renditions {
		if stats[i], err = verifyRendition(r.Dir); err != nil {
			return nil, &JobError{Retryable: true, Msg: fmt.Sprintf("ffmpeg output for rendition %d is incomplete", i), Err: err}
		}
	}
	res.TranscodeTime = time.Since(start)

	pubStart := time.Now()
	entries := make([]masterEntry, 0, len(job.Renditions))
	for i, r := range job.Renditions {
		if err := ctx.Err(); err != nil {
			return nil, cancelled(ctx)
		}
		n, err := publishRendition(ctx, log, t.retry, p.Renditions[i].Dir, r.DestDir, PublishKey(jobID, t.opts.WorkerID))
		if err != nil {
			if ctx.Err() != nil {
				return nil, cancelled(ctx)
			}
			return nil, &JobError{Retryable: true, Msg: "publishing to the NAS failed", Err: err}
		}
		res.OutputBytes += n
		w, hh := targetDims(info.Width, info.Height, r.TargetHeight)
		bw := maxrate(r.VideoBitrate)
		if info.HasAudio {
			bw += r.AudioBitrate
		}
		bw = max(bw, stats[i].PeakBitrate)
		url, _ := ShareURL(job.NASRoot, playlists[i]) // validated above
		res.Renditions = append(res.Renditions, protocol.RenditionResult{
			Resolution: r.Output.Resolution, PlaylistURL: url,
			Width: w, Height: hh, Bandwidth: bw, Encoder: p.Renditions[i].Encoder,
		})
		uri, err := filepath.Rel(job.OutputBase, playlists[i])
		if err != nil {
			return nil, badJob("rendition %d is not reachable from output_base: %v", i, err)
		}
		entries = append(entries, masterEntry{
			Bandwidth: bw, AverageBandwidth: stats[i].AvgBitrate,
			Width: w, Height: hh, URI: filepath.ToSlash(uri),
		})
	}
	master := masterPlaylist(entries, job.SegmentType)
	if err := writeMaster(ctx, log, t.retry, job.MasterPath, master); err != nil {
		if ctx.Err() != nil {
			return nil, cancelled(ctx)
		}
		return nil, &JobError{Retryable: true, Msg: "writing the master playlist failed", Err: err}
	}
	res.OutputBytes += int64(len(master))
	res.ManifestURL, _ = ShareURL(job.NASRoot, job.MasterPath)
	res.PublishTime = time.Since(pubStart)
	log.Info("transcode published", "manifest", res.ManifestURL, "bytes", res.OutputBytes,
		"transcode_time", res.TranscodeTime.Round(time.Millisecond), "publish_time", res.PublishTime.Round(time.Millisecond),
		"fallback", res.FallbackUsed)
	return res, nil
}

// prepareWorkDir creates a fresh, marked scratch dir. An existing dir is
// only deleted if it carries the marker (or is empty).
func prepareWorkDir(work string) error {
	if fi, err := os.Lstat(work); err == nil {
		if !fi.IsDir() || !exists(filepath.Join(work, scratchMarker)) {
			if err := os.Remove(work); err != nil { // only succeeds if empty
				return fmt.Errorf("%s exists and was not created by transcode-worker", work)
			}
		} else if err := os.RemoveAll(work); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(work, scratchMarker), []byte("transcode-worker scratch dir, safe to delete\n"), 0o644)
}

// checkDisk refuses the job when the scratch volume is clearly too small:
// estimated output (all renditions at their target bitrates, +20%) plus the
// configured safety margin. Retryable: another worker may have room.
func (t *Transcoder) checkDisk(log *slog.Logger, job *ResolvedJob, info *probeInfo) error {
	if t.opts.DiskFree == nil {
		return nil
	}
	free, err := t.opts.DiskFree(t.opts.TempDir)
	if err != nil {
		log.Warn("cannot check free scratch space", "dir", t.opts.TempDir, "err", err)
		return nil
	}
	var bps float64
	for _, r := range job.Renditions {
		bps += float64(r.VideoBitrate)
		if info.HasAudio {
			bps += float64(r.AudioBitrate)
		}
	}
	need := uint64(bps/8*info.Duration.Seconds()*1.2) + t.opts.MinFreeDiskBytes
	if free < need {
		return &JobError{Retryable: true, Msg: fmt.Sprintf("not enough scratch space in %s: need about %d MB, %d MB free",
			t.opts.TempDir, need>>20, free>>20)}
	}
	return nil
}

// softwarePlan replaces every hardware encoder with its software
// counterpart. ok is false if there is nothing to replace or some hardware
// rendition has no verified software encoder.
func (t *Transcoder) softwarePlan(p *plan) (*plan, bool) {
	sw := *p
	sw.Renditions = slices.Clone(p.Renditions)
	changed := false
	for i, r := range sw.Renditions {
		if !isHardware(r.Encoder) {
			continue
		}
		alt := softwareFallback(r.Encoder, t.caps)
		if alt == "" {
			return nil, false
		}
		sw.Renditions[i].Encoder = alt
		changed = true
	}
	return &sw, changed
}

// transcode runs one ffmpeg process for the plan, reporting progress and
// enforcing the stall watchdog.
func (t *Transcoder) transcode(ctx context.Context, log *slog.Logger, p *plan, duration time.Duration, h Hooks) error {
	for _, r := range p.Renditions {
		if err := os.RemoveAll(r.Dir); err != nil {
			return &JobError{Retryable: true, Msg: "cannot prepare scratch dir", Err: err}
		}
		if err := os.MkdirAll(r.Dir, 0o755); err != nil {
			return &JobError{Retryable: true, Msg: "cannot prepare scratch dir", Err: err}
		}
	}
	args := p.args()
	log.Debug("starting ffmpeg", "path", t.opts.FFmpegPath, "args", args)

	var (
		stalled   atomic.Bool
		stallTmr  *time.Timer
		notify    = make(chan struct{}, 1)
		proc      *procutil.Process
		procReady = make(chan struct{})
	)
	tracker := newProgressTracker(duration, func(_ Progress, advanced bool) {
		if advanced && stallTmr != nil {
			stallTmr.Reset(t.opts.StallTimeout)
		}
		select {
		case notify <- struct{}{}:
		default:
		}
	})
	stdout := newLineSplitter(maxProgressLine, tracker.Line)
	stderr := newRingBuffer(stderrKeep)
	cmd := exec.Command(t.opts.FFmpegPath, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = waitDelay

	if t.opts.StallTimeout > 0 {
		// Armed before Start so the tracker never sees a nil timer race; the
		// callback waits for proc to be set.
		stallTmr = time.AfterFunc(t.opts.StallTimeout, func() {
			<-procReady
			if proc != nil {
				stalled.Store(true)
				_ = proc.Kill()
			}
		})
		defer stallTmr.Stop()
	}
	var err error
	proc, err = procutil.Start(ctx, cmd, t.opts.Priority)
	close(procReady)
	if err != nil {
		if ctx.Err() != nil {
			return cancelled(ctx)
		}
		return &JobError{Retryable: true, Msg: "cannot start ffmpeg", Err: err}
	}
	if h.OnProcessStart != nil {
		h.OnProcessStart(proc.PID())
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	if h.OnProgress != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reportProgress(done, notify, tracker, h.OnProgress)
		}()
	}
	werr := proc.Wait()
	stdout.Flush()
	close(done)
	wg.Wait()

	if werr == nil {
		return nil
	}
	switch {
	case ctx.Err() != nil:
		return cancelled(ctx)
	case stalled.Load():
		return &JobError{Retryable: true, Msg: fmt.Sprintf("ffmpeg stalled: no progress for %v, killed", t.opts.StallTimeout)}
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		return &JobError{Retryable: true, Msg: fmt.Sprintf("ffmpeg failed (%v)%s", werr, tailSuffix(stderr.Tail(12, 1500)))}
	}
	return &JobError{Retryable: true, Msg: "ffmpeg failed" + tailSuffix(stderr.Tail(12, 1500)), Err: werr}
}

// reportProgress calls fn with the latest progress whenever there is news,
// at most once per progressInterval. It runs on its own goroutine so a slow
// fn never delays reading ffmpeg's output.
func reportProgress(done <-chan struct{}, notify <-chan struct{}, tr *progressTracker, fn func(Progress)) {
	var last time.Time
	for {
		select {
		case <-done:
			return
		case <-notify:
		}
		if wait := time.Until(last.Add(progressInterval)); wait > 0 {
			tm := time.NewTimer(wait)
			select {
			case <-done:
				tm.Stop()
				return
			case <-tm.C:
			}
		}
		last = time.Now()
		p, _ := tr.Snapshot()
		fn(p)
	}
}

// CleanupOrphans removes scratch dirs under TempDir left by crashes, except
// keep (job IDs or full scratch paths). Only direct children that carry the
// scratch marker are removed; symlinks are never followed.
func (t *Transcoder) CleanupOrphans(keep ...string) error {
	entries, err := os.ReadDir(t.opts.TempDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := func(name string) bool {
		full := filepath.Join(t.opts.TempDir, name)
		for _, k := range keep {
			if k == name || filepath.Clean(k) == full {
				return true
			}
		}
		return false
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || kept(e.Name()) { // a symlink entry is not IsDir
			continue
		}
		dir := filepath.Join(t.opts.TempDir, e.Name())
		if !exists(filepath.Join(dir, scratchMarker)) {
			continue
		}
		t.log.Info("removing orphaned scratch dir", "dir", dir)
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
