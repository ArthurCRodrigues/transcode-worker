package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// fakeEnv is a NAS directory with an input file and a Transcoder wired to
// the fake ffmpeg/ffprobe.
type fakeEnv struct {
	nas, temp string
	ffmpeg    string
	tr        *Transcoder
	job       *ResolvedJob
}

func newFakeEnv(t *testing.T, ffmpegMode, probeMode string, caps *Capabilities, mod func(*Options)) *fakeEnv {
	t.Helper()
	nas, temp := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(nas, "raw"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nas, "raw", "movie.mkv"), []byte("not really a movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := &fakeEnv{nas: nas, temp: temp, ffmpeg: fakeTool(t, "ffmpeg-"+ffmpegMode)}
	o := Options{
		FFmpegPath: e.ffmpeg, FFprobePath: fakeTool(t, "ffprobe-"+probeMode), TempDir: temp,
		EncoderFallback: true, ProbeTimeout: 5 * time.Second, Logger: testLogger(t),
	}
	if mod != nil {
		mod(&o)
	}
	if caps == nil {
		caps = &Capabilities{Encoders: []string{"libx264", "libx265"}}
	}
	e.tr = New(o, caps)
	e.tr.retry = fastRetry
	rj, err := Resolve(basicJob("job-42"), nas)
	if err != nil {
		t.Fatal(err)
	}
	e.job = rj
	return e
}

func (e *fakeEnv) assertNothingPublished(t *testing.T) {
	t.Helper()
	mustNotExist(t, filepath.Join(e.nas, "processed"))
}

func (e *fakeEnv) assertScratchGone(t *testing.T) {
	t.Helper()
	mustNotExist(t, e.tr.WorkDir("job-42"))
}

func runWithTimeout(t *testing.T, ctx context.Context, e *fakeEnv, h Hooks, d time.Duration) (*Result, error) {
	t.Helper()
	type out struct {
		res *Result
		err error
	}
	ch := make(chan out, 1)
	go func() {
		res, err := e.tr.Run(ctx, e.job, h)
		ch <- out{res, err}
	}()
	select {
	case o := <-ch:
		return o.res, o.err
	case <-time.After(d):
		t.Fatalf("Run did not return within %v", d)
		return nil, nil
	}
}

func TestRunFakeSuccess(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "ok", nil, nil)
	var starts []int
	res, err := runWithTimeout(t, context.Background(), e, Hooks{OnProcessStart: func(pid int) { starts = append(starts, pid) }}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.ManifestURL != "/processed/movie/master.m3u8" || res.FallbackUsed {
		t.Errorf("result %+v", res)
	}
	if len(res.Renditions) != 2 {
		t.Fatalf("renditions %+v", res.Renditions)
	}
	r0, r1 := res.Renditions[0], res.Renditions[1]
	if r0.PlaylistURL != "/processed/movie/720p/index.m3u8" || r0.Width != 1280 || r0.Height != 720 ||
		r0.Encoder != "libx264" || r0.Bandwidth != 2_750_000+128_000 || r0.Resolution != "720p" {
		t.Errorf("r0 %+v", r0)
	}
	if r1.PlaylistURL != "/processed/movie/480p/index.m3u8" || r1.Width != 854 || r1.Height != 480 {
		t.Errorf("r1 %+v", r1)
	}
	if len(starts) != 1 {
		t.Errorf("OnProcessStart called %d times", len(starts))
	}
	movie := filepath.Join(e.nas, "processed", "movie")
	master, err := os.ReadFile(filepath.Join(movie, "master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(master), "#EXTM3U\n") || !strings.Contains(string(master), "\n720p/index.m3u8\n") ||
		!strings.Contains(string(master), "RESOLUTION=854x480\n480p/index.m3u8\n") {
		t.Errorf("master:\n%s", master)
	}
	for _, d := range []string{"720p", "480p"} {
		for _, f := range []string{"index.m3u8", "segment_00000.ts", "segment_00002.ts"} {
			mustExist(t, filepath.Join(movie, d, f))
		}
	}
	entries, _ := os.ReadDir(movie)
	if len(entries) != 3 { // 720p, 480p, master.m3u8: no staging/old/temp leftovers
		t.Errorf("leftovers in %s: %v", movie, entries)
	}
	if res.OutputBytes < 6*4096 {
		t.Errorf("OutputBytes = %d", res.OutputBytes)
	}
	e.assertScratchGone(t)
	if left, _ := os.ReadDir(e.temp); len(left) != 0 {
		t.Errorf("temp dir not empty: %v", left)
	}
	// One ffmpeg process for all renditions, audio mapped once per output.
	runs := fakeArgs(t, e.ffmpeg)
	if len(runs) != 1 {
		t.Fatalf("ffmpeg ran %d times", len(runs))
	}
	joined := strings.Join(runs[0], " ")
	if strings.Count(joined, "-map 0:a:0") != 2 || !strings.Contains(joined, "[0:V:0]split=2[s0][s1]") {
		t.Errorf("unexpected args: %s", joined)
	}
}

// TestRunDeadlockRegression: the old worker read stderr with a
// bufio.Scanner; ffmpeg's '\r'-separated stats overflowed its 64 KiB token
// limit, the pipe stopped being drained and ffmpeg blocked forever.
func TestRunDeadlockRegression(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "flood", "ok", nil, nil)
	var calls atomic.Int32
	var last atomic.Value
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := runWithTimeout(t, ctx, e, Hooks{OnProgress: func(p Progress) { calls.Add(1); last.Store(p) }}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("flooded run took %v", d)
	}
	if calls.Load() == 0 {
		t.Error("no progress reported")
	}
	if p, ok := last.Load().(Progress); !ok || p.Percent <= 0 || p.Speed != 2 {
		t.Errorf("last progress %+v", last.Load())
	}
	if len(res.Renditions) != 2 {
		t.Errorf("result %+v", res)
	}
}

func TestRunFFmpegFailure(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "fail", "ok", nil, nil)
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	var je *JobError
	if !errors.As(err, &je) || !je.Retryable {
		t.Fatalf("want retryable JobError, got %v", err)
	}
	for _, s := range []string{"exit status 1", "something bad happened", "Invalid argument"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q lacks %q", err, s)
		}
	}
	if n := len(fakeArgs(t, e.ffmpeg)); n != 1 {
		t.Errorf("software failure must not be retried: %d runs", n)
	}
	e.assertNothingPublished(t)
	e.assertScratchGone(t)
}

func TestRunStallWatchdog(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "hang", "ok", nil, func(o *Options) { o.StallTimeout = time.Second })
	var pid atomic.Int64
	start := time.Now()
	_, err := runWithTimeout(t, context.Background(), e, Hooks{OnProcessStart: func(p int) { pid.Store(int64(p)) }}, 30*time.Second)
	if err == nil || !IsRetryable(err) || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("want retryable stall error, got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("stall detection took %v", d)
	}
	assertProcessGone(t, int(pid.Load()))
	e.assertNothingPublished(t)
	e.assertScratchGone(t)
}

func TestRunHardwareFallback(t *testing.T) {
	t.Parallel()
	caps := &Capabilities{Encoders: []string{"h264_nvenc", "libx264", "libx265"}}
	e := newFakeEnv(t, "nvencfail", "ok", caps, nil)
	var starts atomic.Int32
	res, err := runWithTimeout(t, context.Background(), e, Hooks{OnProcessStart: func(int) { starts.Add(1) }}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FallbackUsed || res.Renditions[0].Encoder != "libx264" || res.Renditions[1].Encoder != "libx264" {
		t.Errorf("result %+v", res)
	}
	if starts.Load() != 2 {
		t.Errorf("OnProcessStart called %d times, want 2", starts.Load())
	}
	runs := fakeArgs(t, e.ffmpeg)
	if len(runs) != 2 || !slices.Contains(runs[0], "h264_nvenc") || slices.Contains(runs[1], "h264_nvenc") {
		t.Errorf("runs: %q", runs)
	}
}

func TestRunHardwareFallbackDisabled(t *testing.T) {
	t.Parallel()
	caps := &Capabilities{Encoders: []string{"h264_nvenc", "libx264"}}
	e := newFakeEnv(t, "nvencfail", "ok", caps, func(o *Options) { o.EncoderFallback = false })
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "libcuda") {
		t.Fatalf("want nvenc failure, got %v", err)
	}
	if n := len(fakeArgs(t, e.ffmpeg)); n != 1 {
		t.Errorf("ffmpeg ran %d times", n)
	}
}

func TestRunSubstitutesUnavailableEncoder(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "ok", nil, nil)
	e.job.Renditions[0].Codec = "h264_qsv"
	res, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FallbackUsed || res.Renditions[0].Encoder != "libx264" {
		t.Errorf("result %+v", res)
	}
}

func TestRunCancel(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "hang", "ok", nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	start := time.Now()
	var pid atomic.Int64
	_, err := runWithTimeout(t, ctx, e, Hooks{OnProcessStart: func(p int) {
		pid.Store(int64(p))
		once.Do(func() { time.AfterFunc(200*time.Millisecond, cancel) }) // let it get going first
	}}, 30*time.Second)
	if !errors.Is(err, context.Canceled) || !IsRetryable(err) {
		t.Fatalf("want cancellation error, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancel took %v", d)
	}
	assertProcessGone(t, int(pid.Load()))
	e.assertNothingPublished(t)
	e.assertScratchGone(t)
}

func TestRunMissingInput(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "ok", nil, nil)
	if err := os.Remove(e.job.InputPath); err != nil {
		t.Fatal(err)
	}
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	var je *JobError
	if !errors.As(err, &je) || je.Retryable || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want non-retryable not-found error, got %v", err)
	}
	if _, err := os.Stat(e.ffmpeg + ".args"); err == nil {
		t.Error("ffmpeg ran for a missing input")
	}
	e.assertScratchGone(t)
}

func TestRunProbeTimeout(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "hang", nil, func(o *Options) { o.ProbeTimeout = 500 * time.Millisecond })
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || !IsRetryable(err) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want retryable timeout, got %v", err)
	}
}

func TestRunNoVideoStream(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "novideo", nil, nil)
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || IsRetryable(err) {
		t.Fatalf("want non-retryable error, got %v", err)
	}
}

func TestRunNoAudio(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "noaudio", nil, nil)
	res, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Renditions[0].Bandwidth != 2_750_000 {
		t.Errorf("bandwidth %d, want maxrate only", res.Renditions[0].Bandwidth)
	}
	if slices.Contains(fakeArgs(t, e.ffmpeg)[0], "0:a:0") {
		t.Error("audio mapped for a source without audio")
	}
}

func TestRunIncompleteOutput(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "noendlist", "ok", nil, nil)
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || !IsRetryable(err) || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("want retryable incomplete-output error, got %v", err)
	}
	e.assertNothingPublished(t)
}

func TestRunDiskCheck(t *testing.T) {
	t.Parallel()
	var asked string
	e := newFakeEnv(t, "ok", "ok", nil, func(o *Options) {
		o.MinFreeDiskBytes = 1 << 20
		o.DiskFree = func(p string) (uint64, error) { asked = p; return 4 << 20, nil }
	})
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || !IsRetryable(err) || !strings.Contains(err.Error(), "scratch space") {
		t.Fatalf("want retryable disk error, got %v", err)
	}
	if asked != e.temp {
		t.Errorf("DiskFree asked about %q, want %q", asked, e.temp)
	}

	// A failing DiskFree does not block the job.
	e2 := newFakeEnv(t, "ok", "ok", nil, func(o *Options) {
		o.DiskFree = func(string) (uint64, error) { return 0, errors.New("statfs failed") }
	})
	if _, err := runWithTimeout(t, context.Background(), e2, Hooks{}, 30*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestRunFMP4(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "ok", nil, nil)
	e.job.SegmentType = segmentTypeFMP4
	if _, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(e.nas, "processed", "movie", "720p", "init.mp4"))
	master, _ := os.ReadFile(filepath.Join(e.nas, "processed", "movie", "master.m3u8"))
	if !strings.Contains(string(master), "#EXT-X-VERSION:7") {
		t.Errorf("master:\n%s", master)
	}
}

func TestRunRefusesForeignScratchDir(t *testing.T) {
	t.Parallel()
	e := newFakeEnv(t, "ok", "ok", nil, nil)
	foreign := e.tr.WorkDir("job-42")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(foreign, "precious.txt")
	if err := os.WriteFile(precious, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runWithTimeout(t, context.Background(), e, Hooks{}, 30*time.Second)
	if err == nil || !IsRetryable(err) {
		t.Fatalf("want retryable error, got %v", err)
	}
	mustExist(t, precious)
}

func TestRunRejectsUnresolvedJob(t *testing.T) {
	t.Parallel()
	tr := New(Options{TempDir: t.TempDir()}, nil)
	if _, err := tr.Run(context.Background(), nil, Hooks{}); err == nil || IsRetryable(err) {
		t.Fatalf("nil job: %v", err)
	}
	if _, err := tr.Run(context.Background(), &ResolvedJob{}, Hooks{}); err == nil || IsRetryable(err) {
		t.Fatalf("empty job: %v", err)
	}
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Fatal("ffmpeg PID was not reported")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		p, err := process.NewProcess(int32(pid))
		if err != nil {
			return
		}
		if st, err := p.Status(); err == nil && slices.Contains(st, process.Zombie) {
			return
		}
		if running, err := p.IsRunning(); err == nil && !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ffmpeg (pid %d) still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRunNoGoroutineLeak runs successful, failing, stalled and cancelled jobs
// and checks that every goroutine Run started has exited. Not parallel, so
// other tests' goroutines do not disturb the count.
func TestRunNoGoroutineLeak(t *testing.T) {
	ok := newFakeEnv(t, "ok", "ok", nil, nil)
	fail := newFakeEnv(t, "fail", "ok", nil, nil)
	stall := newFakeEnv(t, "hang", "ok", nil, func(o *Options) { o.StallTimeout = 300 * time.Millisecond })
	hang := newFakeEnv(t, "hang", "ok", nil, nil)
	before := runtime.NumGoroutine()
	for range 2 {
		_, _ = ok.tr.Run(context.Background(), ok.job, Hooks{OnProgress: func(Progress) {}})
		_, _ = fail.tr.Run(context.Background(), fail.job, Hooks{})
		_, _ = stall.tr.Run(context.Background(), stall.job, Hooks{OnProgress: func(Progress) {}})
		ctx, cancel := context.WithCancel(context.Background())
		_, _ = hang.tr.Run(ctx, hang.job, Hooks{OnProcessStart: func(int) { time.AfterFunc(100*time.Millisecond, cancel) }})
		cancel()
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d before, %d after\n%s", before, runtime.NumGoroutine(), buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}
