package media

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestSelectEncoder(t *testing.T) {
	sw := &Capabilities{Encoders: []string{"libx264", "libx265"}}
	hw := &Capabilities{Encoders: []string{"h264_nvenc", "h264_vaapi", "hevc_qsv", "libx264", "libx265"}}
	pi := &Capabilities{Encoders: []string{"h264_v4l2m2m", "libx264"}}
	none := &Capabilities{}
	cases := []struct {
		name      string
		req       string
		caps      *Capabilities
		fallback  bool
		want      string
		wantFB    bool
		wantErr   bool
		retryable bool
	}{
		{"family sw", "h264", sw, true, "libx264", false, false, false},
		{"family alias", "AVC", sw, true, "libx264", false, false, false},
		{"family hevc alias", "h265", sw, true, "libx265", false, false, false},
		{"family prefers nvenc", "h264", hw, true, "h264_nvenc", false, false, false},
		{"family hevc qsv", "hevc", hw, true, "hevc_qsv", false, false, false},
		{"pi prefers v4l2m2m", "h264", pi, false, "h264_v4l2m2m", false, false, false},
		{"empty means h264", "", sw, true, "libx264", false, false, false},
		{"specific verified", "h264_vaapi", hw, false, "h264_vaapi", false, false, false},
		{"specific software", "libx264", hw, false, "libx264", false, false, false},
		{"specific missing fallback", "h264_nvenc", sw, true, "libx264", true, false, false},
		{"specific missing fallback to hw", "h264_qsv", hw, true, "h264_nvenc", true, false, false},
		{"specific missing no fallback", "h264_nvenc", sw, false, "", false, true, true},
		{"family unavailable", "hevc", pi, true, "", false, true, true},
		{"nothing at all", "h264", none, true, "", false, true, true},
		{"nil caps", "h264", nil, true, "", false, true, true},
		{"unknown codec", "vp9", hw, true, "", false, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, fb, err := SelectEncoder(c.req, c.caps, c.fallback)
			if (err != nil) != c.wantErr || got != c.want || fb != c.wantFB {
				t.Fatalf("SelectEncoder(%q) = %q, %v, %v; want %q, %v, err=%v", c.req, got, fb, err, c.want, c.wantFB, c.wantErr)
			}
			if err != nil {
				var je *JobError
				if !errors.As(err, &je) || je.Retryable != c.retryable {
					t.Fatalf("error %v: want JobError retryable=%v", err, c.retryable)
				}
			}
		})
	}
}

func TestEncoderInfo(t *testing.T) {
	cases := []struct {
		enc, codec, hw string
		ok             bool
	}{
		{"libx264", "h264", "", true},
		{"libx265", "hevc", "", true},
		{"h264_nvenc", "h264", "nvenc", true},
		{"hevc_videotoolbox", "hevc", "videotoolbox", true},
		{"h264_v4l2m2m", "h264", "v4l2m2m", true},
		{"av1_nvenc", "", "", false},
		{"libx264rgb", "", "", false},
		{"h264_cuda", "", "", false},
		{"h264", "", "", false},
	}
	for _, c := range cases {
		codec, hw, ok := encoderInfo(c.enc)
		if codec != c.codec || hw != c.hw || ok != c.ok {
			t.Errorf("encoderInfo(%q) = %q %q %v", c.enc, codec, hw, ok)
		}
	}
}

func TestParseEncoderList(t *testing.T) {
	out := []byte(`Encoders:
 V..... = Video
 A..... = Audio
 ------
 V....D libx264              libx264 H.264 / AVC (codec h264)
 V..... h264_qsv             H.264 (Intel Quick Sync Video acceleration) (codec h264)
 A....D aac                  AAC (Advanced Audio Coding)
 S..... srt                  SubRip subtitle
 V....D hevc_vaapi           H.265/HEVC (VAAPI) (codec hevc)
`)
	got := parseEncoderList(out)
	want := []string{"libx264", "h264_qsv", "hevc_vaapi"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestParseFFmpegVersion(t *testing.T) {
	cases := map[string]string{
		"ffmpeg version 8.1.3 Copyright (c) 2000-2026 the FFmpeg developers\nbuilt with gcc": "8.1.3",
		"ffmpeg version n7.1-3-gabc Copyright":                                               "7.1-3-gabc",
		"ffmpeg version N-118000-g1234 Copyright":                                            "N-118000-g1234",
		"ffmpeg version 6.1.1-3ubuntu5 Copyright (c)":                                        "6.1.1-3ubuntu5",
		"something else": "unknown",
		"":               "unknown",
	}
	for in, want := range cases {
		if got := parseFFmpegVersion([]byte(in)); got != want {
			t.Errorf("parseFFmpegVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeriveTags(t *testing.T) {
	hw, tags := deriveTags([]string{"h264_nvenc", "libx264", "libx265"}, 4)
	if !slices.Equal(hw, []string{"nvenc"}) {
		t.Errorf("hwaccels = %v", hw)
	}
	want := []string{"1080p", "480p", "4k", "720p", "h264", "h264_nvenc", "hevc", "libx264", "libx265", "nvenc"}
	if !slices.Equal(tags, want) {
		t.Errorf("tags = %v, want %v", tags, want)
	}
	// A Raspberry Pi: v4l2m2m and 4 cores is not a 4K machine.
	_, tags = deriveTags([]string{"h264_v4l2m2m", "libx264"}, 4)
	if slices.Contains(tags, "4k") || !slices.Contains(tags, "v4l2m2m") {
		t.Errorf("pi tags = %v", tags)
	}
	// Software only, but plenty of cores.
	_, tags = deriveTags([]string{"libx264"}, 12)
	if !slices.Contains(tags, "4k") || slices.Contains(tags, "hevc") {
		t.Errorf("12-core tags = %v", tags)
	}
}

func TestParseHWAccel(t *testing.T) {
	all, err := parseHWAccel("auto")
	if err != nil || !all("nvenc") || !all("vaapi") {
		t.Error("auto should allow everything")
	}
	none, _ := parseHWAccel("none")
	if none("nvenc") {
		t.Error("none should allow nothing")
	}
	some, err := parseHWAccel(" NVENC, vaapi ,bogus")
	if err == nil {
		t.Error("expected error for unknown family")
	}
	if !some("nvenc") || !some("vaapi") || some("qsv") {
		t.Error("list not applied")
	}
}

func TestTestEncodeArgs(t *testing.T) {
	got := testEncodeArgs("h264_vaapi", "/dev/dri/renderD129")
	want := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-vaapi_device", "/dev/dri/renderD129",
		"-f", "lavfi", "-i", "color=black:s=256x256:r=25:d=0.2", "-frames:v", "5",
		"-vf", "format=nv12,hwupload", "-c:v", "h264_vaapi", "-f", "null", "-"}
	if !slices.Equal(got, want) {
		t.Errorf("vaapi:\n got %q\nwant %q", got, want)
	}
	got = testEncodeArgs("h264_nvenc", "")
	if slices.Contains(got, "-vaapi_device") || !slices.Contains(got, "format=yuv420p") {
		t.Errorf("nvenc: %q", got)
	}
}

// TestDetectCapabilitiesVerifies uses the fake ffmpeg, which lists nvenc,
// qsv and vaapi encoders: nvenc test encodes succeed, vaapi ones fail and
// qsv ones hang. Only what actually encoded may be reported.
func TestDetectCapabilitiesVerifies(t *testing.T) {
	t.Parallel()
	bin := fakeTool(t, "ffmpeg-caps")
	start := time.Now()
	caps, err := DetectCapabilities(context.Background(), ProbeOptions{
		FFmpegPath: bin, Timeout: 2 * time.Second, Logger: testLogger(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("detection took %v; hanging test encodes must time out", d)
	}
	if caps.FFmpegVersion != "7.1.1-fake" {
		t.Errorf("version %q", caps.FFmpegVersion)
	}
	wantEnc := []string{"h264_nvenc", "hevc_nvenc", "libx264"}
	if !slices.Equal(caps.Encoders, wantEnc) {
		t.Errorf("encoders = %v, want %v", caps.Encoders, wantEnc)
	}
	if !slices.Equal(caps.HWAccels, []string{"nvenc"}) {
		t.Errorf("hwaccels = %v", caps.HWAccels)
	}
	for _, bad := range []string{"h264_qsv", "h264_vaapi", "qsv", "vaapi", "libx264rgb", "av1_nvenc"} {
		if slices.Contains(caps.Tags, bad) {
			t.Errorf("tag %q must not be reported: %v", bad, caps.Tags)
		}
	}
	if !caps.Has("h264_nvenc") || caps.Has("h264_vaapi") {
		t.Error("Has disagrees with Encoders")
	}
	// The vaapi test encode must have used the configured device.
	sawVAAPI := false
	for _, a := range fakeArgs(t, bin) {
		if slices.Contains(a, "h264_vaapi") {
			sawVAAPI = slices.Contains(a, defaultVAAPIDevice)
		}
	}
	if !sawVAAPI {
		t.Error("vaapi test encode did not pass -vaapi_device")
	}
}

func TestDetectCapabilitiesHWAccelNone(t *testing.T) {
	t.Parallel()
	bin := fakeTool(t, "ffmpeg-caps")
	caps, err := DetectCapabilities(context.Background(), ProbeOptions{FFmpegPath: bin, HWAccel: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(caps.Encoders, []string{"libx264"}) || len(caps.HWAccels) != 0 {
		t.Errorf("caps = %+v", caps)
	}
	if n := len(fakeArgs(t, bin)); n != 2 {
		t.Errorf("ran ffmpeg %d times, want 2 (-version, -encoders): no test encodes", n)
	}
}

func TestDetectCapabilitiesNoFFmpeg(t *testing.T) {
	t.Parallel()
	_, err := DetectCapabilities(context.Background(), ProbeOptions{FFmpegPath: "/nonexistent/ffmpeg-nope"})
	if err == nil {
		t.Fatal("expected error when ffmpeg cannot run")
	}
}
