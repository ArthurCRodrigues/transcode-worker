// Package testutil generates media fixtures on the fly with ffmpeg's lavfi
// sources, so no binary video files are committed to the repository.
package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// RequireFFmpeg skips the test when ffmpeg/ffprobe are not on PATH.
// Set TRANSCODE_REQUIRE_FFMPEG=1 (CI does) to turn the skip into a failure.
func RequireFFmpeg(t testing.TB) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("TRANSCODE_REQUIRE_FFMPEG") == "1" {
				t.Fatalf("%s not found on PATH but TRANSCODE_REQUIRE_FFMPEG=1", bin)
			}
			t.Skipf("%s not found on PATH", bin)
		}
	}
}

// ClipOptions describes a synthetic test clip.
type ClipOptions struct {
	Name      string  // file name, default "clip.mkv"
	Seconds   float64 // default 2
	Width     int     // default 320
	Height    int     // default 240
	FPS       int     // default 25
	Audio     bool    // add a sine-wave AAC track
	Subtitles bool    // add an SRT text subtitle track (mkv only) — the classic HLS-muxer trap
	TenBit    bool    // encode yuv420p10le to check pixel-format normalisation
}

// GenerateClip writes a synthetic clip into dir and returns its path.
func GenerateClip(t testing.TB, dir string, o ClipOptions) string {
	t.Helper()
	RequireFFmpeg(t)
	if o.Name == "" {
		o.Name = "clip.mkv"
	}
	if o.Seconds == 0 {
		o.Seconds = 2
	}
	if o.Width == 0 {
		o.Width = 320
	}
	if o.Height == 0 {
		o.Height = 240
	}
	if o.FPS == 0 {
		o.FPS = 25
	}
	out := filepath.Join(dir, o.Name)
	dur := strconv.FormatFloat(o.Seconds, 'f', 3, 64)
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d:duration=%s", o.Width, o.Height, o.FPS, dur)}
	inputs := 1
	if o.Audio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+dur)
		inputs++
	}
	if o.Subtitles {
		srt := filepath.Join(dir, o.Name+".srt")
		if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:01,000\nhello\n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-i", srt)
		inputs++
	}
	for i := 0; i < inputs; i++ {
		args = append(args, "-map", strconv.Itoa(i))
	}
	pixFmt := "yuv420p"
	if o.TenBit {
		pixFmt = "yuv420p10le"
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", pixFmt, "-g", strconv.Itoa(o.FPS))
	if o.Audio {
		args = append(args, "-c:a", "aac", "-b:a", "64k")
	}
	if o.Subtitles {
		args = append(args, "-c:s", "srt")
	}
	args = append(args, out)
	cmd := exec.Command("ffmpeg", args...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate clip: %v\n%s", err, b)
	}
	return out
}
