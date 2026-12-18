package media

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/testutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Tests in this file run the real ffmpeg/ffprobe (skipped when missing,
// failing when TRANSCODE_REQUIRE_FFMPEG=1).

func realCaps(t *testing.T) *Capabilities {
	t.Helper()
	testutil.RequireFFmpeg(t)
	caps, err := DetectCapabilities(context.Background(), ProbeOptions{Logger: testLogger(t)})
	if err != nil {
		t.Fatal(err)
	}
	return caps
}

func TestDetectCapabilitiesReal(t *testing.T) {
	t.Parallel()
	caps := realCaps(t)
	if !caps.Has("libx264") {
		t.Fatalf("libx264 not found: %+v", caps)
	}
	if caps.FFmpegVersion == "" || caps.FFmpegVersion == "unknown" {
		t.Errorf("version %q", caps.FFmpegVersion)
	}
	for _, tag := range []string{"h264", "libx264", "480p", "720p", "1080p"} {
		if !slices.Contains(caps.Tags, tag) {
			t.Errorf("missing tag %q in %v", tag, caps.Tags)
		}
	}
	// Every reported hardware encoder must really encode.
	for _, enc := range caps.Encoders {
		if !isHardware(enc) {
			continue
		}
		out, err := exec.Command("ffmpeg", testEncodeArgs(enc, defaultVAAPIDevice)...).CombinedOutput()
		if err != nil {
			t.Errorf("reported %s but it fails: %v\n%s", enc, err, out)
		}
	}
	t.Logf("capabilities: %+v", caps)
}

type streamInfo struct {
	Width, Height int
	PixFmt        string
}

func probeStream(t *testing.T, path string) streamInfo {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height,pix_fmt", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	// MPEG-TS files list the stream once per program too: use the first line.
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	f := strings.Split(strings.TrimSpace(first), ",")
	if len(f) < 3 {
		t.Fatalf("ffprobe %s: %q", path, out)
	}
	w, _ := strconv.Atoi(f[0])
	h, _ := strconv.Atoi(f[1])
	return streamInfo{w, h, f[2]}
}

// TestRunRealFFmpeg is the end-to-end check of the pipeline on a clip with
// every classic trap: an SRT subtitle track (breaks the HLS muxer without
// explicit -map), 10-bit video (unplayable in browsers unless converted),
// and a 1080p rendition requested from a 240p source (must not upscale).
func TestRunRealFFmpeg(t *testing.T) {
	t.Parallel()
	caps := realCaps(t)
	nas, temp := t.TempDir(), t.TempDir()
	rawDir := filepath.Join(nas, "raw")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.GenerateClip(t, rawDir, testutil.ClipOptions{Name: "movie.mkv", Seconds: 4, Width: 320, Height: 240,
		Audio: true, Subtitles: true, TenBit: true})

	// An older publication of the 240p rendition must be replaced cleanly.
	old240 := filepath.Join(nas, "processed", "movie", "240p")
	writeFiles(t, old240, map[string]string{"index.m3u8": "#EXTM3U\n", "segment_00099.ts": "stale"})

	job := &protocol.Job{
		JobID: "real-1",
		Input: protocol.Input{SourceURL: "raw/movie.mkv"},
		Outputs: []protocol.Output{
			{Resolution: "1080p", Bitrate: "3M", Codec: "h264", DestPath: "processed/movie/1080p"}, // best encoder here, maybe hardware
			{Resolution: "240p", Bitrate: "400k", Codec: "libx264", DestPath: "processed/movie/240p"},
			{Resolution: "source", Bitrate: "1M", Codec: "libx264", DestPath: "processed/movie/source"},
		},
		HLSSettings: protocol.HLSSettings{SegmentTime: 1},
	}
	rj, err := Resolve(job, nas)
	if err != nil {
		t.Fatal(err)
	}
	tr := New(Options{TempDir: temp, EncoderFallback: true, X264Preset: "ultrafast", StallTimeout: 30 * time.Second,
		Logger: testLogger(t)}, caps)
	var progress []Progress
	res, err := tr.Run(context.Background(), rj, Hooks{OnProgress: func(p Progress) { progress = append(progress, p) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %+v", res)
	if len(progress) == 0 {
		t.Error("no progress reported")
	}

	movie := filepath.Join(nas, "processed", "movie")
	segCounts := map[string]int{}
	for _, r := range res.Renditions {
		name := filepath.Base(filepath.Dir(r.PlaylistURL))
		dir := filepath.Join(movie, name)
		st, err := verifyRendition(dir)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		segCounts[name] = st.Segments
		info := probeStream(t, filepath.Join(dir, st.SegmentFiles[0]))
		if info.PixFmt != "yuv420p" {
			t.Errorf("%s: pix_fmt %s, want yuv420p", name, info.PixFmt)
		}
		if info.Height > 240 || info.Width > 320 {
			t.Errorf("%s: %dx%d, upscaled from 320x240", name, info.Width, info.Height)
		}
		if info.Width != r.Width || info.Height != r.Height {
			t.Errorf("%s: produced %dx%d but reported %dx%d", name, info.Width, info.Height, r.Width, r.Height)
		}
	}
	if segCounts["1080p"] < 3 || segCounts["1080p"] != segCounts["240p"] || segCounts["240p"] != segCounts["source"] {
		t.Errorf("segment counts differ (keyframes not aligned?): %v", segCounts)
	}
	mustNotExist(t, filepath.Join(old240, "segment_00099.ts"))

	master, err := os.ReadFile(filepath.Join(movie, "master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(master)), "\n")
	if lines[0] != "#EXTM3U" || strings.Count(string(master), "#EXT-X-STREAM-INF:") != 3 {
		t.Fatalf("master:\n%s", master)
	}
	for i, l := range lines {
		if strings.HasPrefix(l, "#EXT-X-STREAM-INF:") {
			mustExist(t, filepath.Join(movie, filepath.FromSlash(lines[i+1])))
		}
	}
	if got := listDir(t, movie); !slices.Equal(got, []string{"1080p", "240p", "master.m3u8", "source"}) {
		t.Errorf("leftovers next to renditions: %v", got)
	}
	mustNotExist(t, tr.WorkDir("real-1"))
}

// TestRunRealPortraitFMP4 checks rotation-aware sizing (a phone video stored
// landscape with a 90 degree display matrix) and fMP4 segments.
func TestRunRealPortraitFMP4(t *testing.T) {
	t.Parallel()
	caps := realCaps(t)
	nas, temp, gen := t.TempDir(), t.TempDir(), t.TempDir()
	clip := testutil.GenerateClip(t, gen, testutil.ClipOptions{Name: "land.mp4", Seconds: 2, Width: 640, Height: 480, Audio: true})
	rotated := filepath.Join(nas, "phone.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-display_rotation", "90",
		"-i", clip, "-c", "copy", rotated).CombinedOutput(); err != nil {
		t.Skipf("cannot create a rotated clip with this ffmpeg: %v\n%s", err, out)
	}
	job := &protocol.Job{
		JobID:       "real-2",
		Input:       protocol.Input{SourceURL: "/phone.mp4"},
		Outputs:     []protocol.Output{{Resolution: "240p", Bitrate: "300k", Codec: "libx264", DestPath: "out/240p"}},
		HLSSettings: protocol.HLSSettings{SegmentTime: 1, SegmentType: "fmp4"},
	}
	rj, err := Resolve(job, nas)
	if err != nil {
		t.Fatal(err)
	}
	res, err := New(Options{TempDir: temp, X264Preset: "ultrafast", Logger: testLogger(t)}, caps).Run(context.Background(), rj, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	r := res.Renditions[0]
	if r.Width != 240 || r.Height != 320 {
		t.Errorf("reported %dx%d, want 240x320 (short side = 240)", r.Width, r.Height)
	}
	dir := filepath.Join(nas, "out", "240p")
	mustExist(t, filepath.Join(dir, "init.mp4"))
	if info := probeStream(t, filepath.Join(dir, "index.m3u8")); info.Width != 240 || info.Height != 320 {
		t.Errorf("produced %dx%d, want 240x320", info.Width, info.Height)
	}
	master, _ := os.ReadFile(filepath.Join(nas, "out", "master.m3u8"))
	if !strings.Contains(string(master), "#EXT-X-VERSION:7") || !strings.Contains(string(master), "RESOLUTION=240x320") {
		t.Errorf("master:\n%s", master)
	}
}

func TestRunRealMissingInput(t *testing.T) {
	t.Parallel()
	testutil.RequireFFmpeg(t)
	nas := t.TempDir()
	rj, err := Resolve(basicJob("real-3"), nas)
	if err != nil {
		t.Fatal(err)
	}
	tr := New(Options{TempDir: t.TempDir()}, &Capabilities{Encoders: []string{"libx264"}})
	_, err = tr.Run(context.Background(), rj, Hooks{})
	var je *JobError
	if !errors.As(err, &je) || je.Retryable {
		t.Fatalf("want non-retryable JobError, got %v", err)
	}
}
