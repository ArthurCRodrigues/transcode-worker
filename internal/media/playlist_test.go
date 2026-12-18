package media

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMasterPlaylist(t *testing.T) {
	entries := []masterEntry{
		{Bandwidth: 1_228_000, Width: 854, Height: 480, URI: "480p/index.m3u8"},
		{Bandwidth: 5_628_000, AverageBandwidth: 4_100_000, Width: 1920, Height: 1080, URI: "1080p/index.m3u8"},
		{Bandwidth: 2_878_000, URI: "../other/720p/index.m3u8"},
	}
	got := string(masterPlaylist(entries, "mpegts"))
	want := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-STREAM-INF:BANDWIDTH=5628000,AVERAGE-BANDWIDTH=4100000,RESOLUTION=1920x1080
1080p/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2878000
../other/720p/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1228000,RESOLUTION=854x480
480p/index.m3u8
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(string(masterPlaylist(entries[:1], "fmp4")), "#EXT-X-VERSION:7\n") {
		t.Error("fmp4 master should be version 7")
	}
}

func TestTargetDims(t *testing.T) {
	cases := []struct {
		srcW, srcH, target, w, h int
	}{
		{1920, 1080, 720, 1280, 720},
		{1920, 1080, 480, 854, 480},    // 853.33 rounds to the nearest even: 854
		{1920, 1080, 2160, 1920, 1080}, // never upscale
		{1920, 1080, 0, 1920, 1080},
		{1920, 817, 0, 1920, 816},    // odd source: trimmed to even
		{1920, 817, 1080, 1918, 816}, // verified against ffmpeg 8.1 (testsrc, true 817 rows)
		{1000, 701, 240, 342, 240},   // verified against ffmpeg 8.1
		{320, 240, 240, 320, 240},
		{1080, 1920, 720, 720, 1280}, // portrait: the label names the short side
		{1080, 1920, 1080, 1080, 1920},
		{240, 322, 120, 120, 162}, // verified against ffmpeg 8.1 (rotated clip)
		{0, 0, 720, 0, 0},
	}
	for _, c := range cases {
		w, h := targetDims(c.srcW, c.srcH, c.target)
		if w != c.w || h != c.h {
			t.Errorf("targetDims(%d, %d, %d) = %dx%d, want %dx%d", c.srcW, c.srcH, c.target, w, h, c.w, c.h)
		}
	}
}

func TestParseMediaPlaylist(t *testing.T) {
	pl, err := parseMediaPlaylist([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXTINF:4.000000,\nsegment_00000.m4s\n#EXTINF:1.5,\nsegment_00001.m4s\n#EXT-X-ENDLIST\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !pl.Ended || pl.InitURI != "init.mp4" || len(pl.Segments) != 2 || pl.Segments[1].Duration != 1.5 || pl.Segments[1].URI != "segment_00001.m4s" {
		t.Errorf("parsed %+v", pl)
	}
	for _, bad := range []string{"", "not a playlist\n", "#EXTM3U\nsegment.ts\n", "#EXTM3U\n#EXTINF:abc,\nx.ts\n", "#EXTM3U\n#EXT-X-MAP:BYTERANGE=1\n"} {
		if _, err := parseMediaPlaylist([]byte(bad)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestVerifyRendition(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	playlist := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("s0.ts", 250_000)
	write("s1.ts", 125_000)
	playlist("#EXTINF:2,\ns0.ts\n#EXTINF:2,\ns1.ts\n#EXT-X-ENDLIST\n")
	st, err := verifyRendition(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Segments != 2 || st.PeakBitrate != 1_000_000 || st.AvgBitrate != 750_000 {
		t.Errorf("stats %+v", st)
	}
	playlist("#EXTINF:2,\ns0.ts\n") // unfinished
	if _, err := verifyRendition(dir); err == nil || !strings.Contains(err.Error(), "ENDLIST") {
		t.Errorf("unfinished playlist: %v", err)
	}
	playlist("#EXTINF:2,\nmissing.ts\n#EXT-X-ENDLIST\n")
	if _, err := verifyRendition(dir); err == nil {
		t.Error("missing segment not detected")
	}
	write("empty.ts", 0)
	playlist("#EXTINF:2,\nempty.ts\n#EXT-X-ENDLIST\n")
	if _, err := verifyRendition(dir); err == nil {
		t.Error("empty segment not detected")
	}
	playlist("#EXTINF:2,\n../s0.ts\n#EXT-X-ENDLIST\n")
	if _, err := verifyRendition(dir); err == nil {
		t.Error("segment outside the rendition dir accepted")
	}
}

func TestParseProbe(t *testing.T) {
	info, err := parseProbe([]byte(`{"streams":[
		{"codec_type":"video","codec_name":"mjpeg","width":600,"height":600,"disposition":{"attached_pic":1}},
		{"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"pix_fmt":"yuv420p10le","field_order":"progressive","disposition":{"attached_pic":0}},
		{"codec_type":"subtitle","codec_name":"subrip"},
		{"codec_type":"audio","codec_name":"eac3"}],
		"format":{"duration":"5423.120000"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := probeInfo{Duration: 5423120 * time.Millisecond, Width: 3840, Height: 2160, HasAudio: true, VideoCodec: "hevc", PixFmt: "yuv420p10le"}
	if *info != want {
		t.Errorf("got %+v want %+v", *info, want)
	}

	// Phone video: stored landscape, displayed portrait.
	info, err = parseProbe([]byte(`{"streams":[{"codec_type":"video","width":1920,"height":1080,
		"side_data_list":[{"side_data_type":"Display Matrix","rotation":-90}]}],"format":{"duration":"3"}}`))
	if err != nil || info.Width != 1080 || info.Height != 1920 || info.HasAudio {
		t.Errorf("rotated: %+v %v", info, err)
	}
	info, err = parseProbe([]byte(`{"streams":[{"codec_type":"video","width":1920,"height":1080,"field_order":"tt","tags":{"rotate":"270"},"duration":"7.5"}],"format":{}}`))
	if err != nil || info.Width != 1080 || info.Duration != 7500*time.Millisecond || !info.Interlaced {
		t.Errorf("rotate tag / stream duration: %+v %v", info, err)
	}

	if _, err := parseProbe([]byte(`{"streams":[{"codec_type":"audio"}],"format":{"duration":"3"}}`)); err != errNoVideo {
		t.Errorf("audio only: %v", err)
	}
	if _, err := parseProbe([]byte(`not json`)); err == nil {
		t.Error("garbage accepted")
	}
}
