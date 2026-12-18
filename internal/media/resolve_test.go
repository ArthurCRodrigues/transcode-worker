package media

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// testRoot is an absolute NAS root valid on the OS running the tests.
func testRoot() string {
	if runtime.GOOS == "windows" {
		return `Z:\nas`
	}
	return "/mnt/nas"
}

func TestResolveValid(t *testing.T) {
	root := testRoot()
	rj, err := Resolve(basicJob("job-1"), root)
	if err != nil {
		t.Fatal(err)
	}
	j := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	if rj.InputPath != j("raw/movie.mkv") {
		t.Errorf("InputPath = %q", rj.InputPath)
	}
	if rj.OutputBase != j("processed/movie") {
		t.Errorf("OutputBase = %q", rj.OutputBase)
	}
	if rj.MasterPath != j("processed/movie/master.m3u8") {
		t.Errorf("MasterPath = %q", rj.MasterPath)
	}
	if rj.SegmentTime != 6 || rj.SegmentType != "mpegts" || rj.AudioChannels != 2 {
		t.Errorf("defaults: %d %q %d", rj.SegmentTime, rj.SegmentType, rj.AudioChannels)
	}
	r0, r1 := rj.Renditions[0], rj.Renditions[1]
	if r0.DestDir != j("processed/movie/720p") || r1.DestDir != j("processed/movie/480p") {
		t.Errorf("dest dirs: %q %q", r0.DestDir, r1.DestDir)
	}
	if r0.TargetHeight != 720 || r0.VideoBitrate != 2_500_000 || r0.Codec != "h264" {
		t.Errorf("r0 = %+v", r0)
	}
	if r1.VideoBitrate != 1_000_000 || r1.Codec != "libx264" || r1.AudioCodec != "aac" || r1.AudioBitrate != 128_000 {
		t.Errorf("r1 = %+v", r1)
	}
	if got := rj.DestDirs(); len(got) != 2 || got[0] != r0.DestDir || got[1] != r1.DestDir {
		t.Errorf("DestDirs = %v", got)
	}
}

func TestResolveOptions(t *testing.T) {
	root := testRoot()
	job := basicJob("job-2")
	job.OutputBase = "/library/movie"
	job.HLSSettings = protocol.HLSSettings{MasterPlaylistName: "Main.M3U8", SegmentTime: 4, SegmentType: "FMP4"}
	job.AudioConfig = protocol.AudioConfig{Codec: "AAC", Bitrate: "96k", Channels: -1}
	job.Outputs[0].Resolution = "4K"
	job.Outputs[0].Codec = "HEVC_NVENC"
	job.Outputs[0].AudioBitrate = "192k"
	job.Outputs[1].Resolution = "Source"
	job.Outputs[1].Codec = "h265"
	job.Outputs[1].Bitrate = "2.5m"
	rj, err := Resolve(job, root)
	if err != nil {
		t.Fatal(err)
	}
	if rj.OutputBase != filepath.Join(root, "library", "movie") || filepath.Base(rj.MasterPath) != "Main.M3U8" {
		t.Errorf("OutputBase %q MasterPath %q", rj.OutputBase, rj.MasterPath)
	}
	if rj.SegmentTime != 4 || rj.SegmentType != "fmp4" || rj.AudioChannels != -1 {
		t.Errorf("settings: %d %q %d", rj.SegmentTime, rj.SegmentType, rj.AudioChannels)
	}
	r0, r1 := rj.Renditions[0], rj.Renditions[1]
	if r0.TargetHeight != 2160 || r0.Resolution != "4k" || r0.Codec != "hevc_nvenc" || r0.AudioBitrate != 192_000 {
		t.Errorf("r0 = %+v", r0)
	}
	if r1.TargetHeight != 0 || r1.Codec != "hevc" || r1.VideoBitrate != 2_500_000 || r1.AudioBitrate != 96_000 {
		t.Errorf("r1 = %+v", r1)
	}
}

func TestResolveCompatAbsoluteInsideRoot(t *testing.T) {
	root := testRoot()
	job := basicJob("job-3")
	job.Input.SourceURL = filepath.Join(root, "raw", "a.mkv")
	rj, err := Resolve(job, root)
	if err != nil {
		t.Fatal(err)
	}
	if rj.InputPath != filepath.Join(root, "raw", "a.mkv") {
		t.Errorf("InputPath = %q", rj.InputPath)
	}
}

func TestResolveRejects(t *testing.T) {
	root := testRoot()
	cases := []struct {
		name string
		mod  func(j *protocol.Job)
		want string // substring of the error
	}{
		{"nil outputs", func(j *protocol.Job) { j.Outputs = nil }, "no outputs"},
		{"too many outputs", func(j *protocol.Job) {
			for i := range 8 {
				j.Outputs = append(j.Outputs, protocol.Output{Resolution: "240p", Bitrate: "300k", DestPath: "x/" + string(rune('a'+i))})
			}
		}, "at most"},
		{"bad job id traversal", func(j *protocol.Job) { j.JobID = "../../etc" }, "job_id"},
		{"bad job id empty", func(j *protocol.Job) { j.JobID = "" }, "job_id"},
		{"bad job id slash", func(j *protocol.Job) { j.JobID = "a/b" }, "job_id"},
		{"input traversal", func(j *protocol.Job) { j.Input.SourceURL = "../x" }, "escapes"},
		{"input nested traversal", func(j *protocol.Job) { j.Input.SourceURL = "a/../../x" }, "escapes"},
		{"input backslash traversal", func(j *protocol.Job) { j.Input.SourceURL = `..\x` }, "escapes"},
		{"input drive letter", func(j *protocol.Job) { j.Input.SourceURL = `C:\x` }, "drive"},
		{"input drive relative", func(j *protocol.Job) { j.Input.SourceURL = `C:x` }, "drive"},
		{"input UNC", func(j *protocol.Job) { j.Input.SourceURL = `\\server\share` }, "UNC"},
		{"input double slash", func(j *protocol.Job) { j.Input.SourceURL = "//server/share/x" }, "UNC"},
		{"input empty", func(j *protocol.Job) { j.Input.SourceURL = "" }, "empty"},
		{"input root", func(j *protocol.Job) { j.Input.SourceURL = "/" }, "root"},
		{"input url", func(j *protocol.Job) { j.Input.SourceURL = "smb://nas/raw/a.mkv" }, "URL"},
		{"input nul", func(j *protocol.Job) { j.Input.SourceURL = "a\x00b" }, "NUL"},
		{"dest traversal", func(j *protocol.Job) { j.Outputs[0].DestPath = "processed/../../etc" }, "escapes"},
		{"dest empty", func(j *protocol.Job) { j.Outputs[0].DestPath = "" }, "empty"},
		{"dest root", func(j *protocol.Job) { j.Outputs[0].DestPath = "/" }, "root"},
		{"dest dot", func(j *protocol.Job) { j.Outputs[0].DestPath = "a/.." }, "root"},
		{"duplicate dests", func(j *protocol.Job) { j.Outputs[1].DestPath = j.Outputs[0].DestPath }, "same dest_path"},
		{"duplicate dests case", func(j *protocol.Job) { j.Outputs[1].DestPath = "/Processed/Movie/720P" }, "same dest_path"},
		{"duplicate dests slash forms", func(j *protocol.Job) { j.Outputs[1].DestPath = `processed\movie\720p\` }, "same dest_path"},
		{"nested dests", func(j *protocol.Job) { j.Outputs[1].DestPath = "processed/movie/720p/low" }, "nested"},
		{"dest contains input", func(j *protocol.Job) { j.Outputs[0].DestPath = "raw" }, "contains the input"},
		{"dest is input", func(j *protocol.Job) { j.Outputs[0].DestPath = "raw/movie.mkv" }, "contains the input"},
		{"bad resolution", func(j *protocol.Job) { j.Outputs[0].Resolution = "999p" }, "resolution"},
		{"empty resolution", func(j *protocol.Job) { j.Outputs[0].Resolution = "" }, "resolution"},
		{"bad bitrate unit", func(j *protocol.Job) { j.Outputs[0].Bitrate = "5G" }, "bitrate"},
		{"bad bitrate text", func(j *protocol.Job) { j.Outputs[0].Bitrate = "fast" }, "bitrate"},
		{"bad bitrate empty", func(j *protocol.Job) { j.Outputs[0].Bitrate = "" }, "bitrate"},
		{"bitrate negative", func(j *protocol.Job) { j.Outputs[0].Bitrate = "-5M" }, "bitrate"},
		{"bitrate too low", func(j *protocol.Job) { j.Outputs[0].Bitrate = "10k" }, "out of range"},
		{"bitrate too high", func(j *protocol.Job) { j.Outputs[0].Bitrate = "500M" }, "out of range"},
		{"audio bitrate bad", func(j *protocol.Job) { j.Outputs[0].AudioBitrate = "loud" }, "audio_bitrate"},
		{"audio bitrate too high", func(j *protocol.Job) { j.AudioConfig.Bitrate = "5M" }, "audio_bitrate"},
		{"unknown codec", func(j *protocol.Job) { j.Outputs[0].Codec = "vp9" }, "codec"},
		{"codec injection", func(j *protocol.Job) { j.Outputs[0].Codec = "libx264 -f" }, "codec"},
		{"unknown hw family", func(j *protocol.Job) { j.Outputs[0].Codec = "h264_cuda" }, "codec"},
		{"audio codec", func(j *protocol.Job) { j.AudioConfig.Codec = "flac" }, "audio codec"},
		{"audio codec copy", func(j *protocol.Job) { j.Outputs[1].AudioCodec = "copy" }, "audio codec"},
		{"audio channels", func(j *protocol.Job) { j.AudioConfig.Channels = 12 }, "channels"},
		{"segment time high", func(j *protocol.Job) { j.HLSSettings.SegmentTime = 61 }, "segment_time"},
		{"segment time negative", func(j *protocol.Job) { j.HLSSettings.SegmentTime = -1 }, "segment_time"},
		{"segment type", func(j *protocol.Job) { j.HLSSettings.SegmentType = "webm" }, "segment_type"},
		{"master with dir", func(j *protocol.Job) { j.HLSSettings.MasterPlaylistName = "../master.m3u8" }, "master_playlist_name"},
		{"master with backslash", func(j *protocol.Job) { j.HLSSettings.MasterPlaylistName = `a\master.m3u8` }, "master_playlist_name"},
		{"master extension", func(j *protocol.Job) { j.HLSSettings.MasterPlaylistName = "master.txt" }, "master_playlist_name"},
		{"master colon", func(j *protocol.Job) { j.HLSSettings.MasterPlaylistName = "C:master.m3u8" }, "master_playlist_name"},
		{"master collides with rendition playlist", func(j *protocol.Job) {
			j.OutputBase = "processed/movie/720p"
			j.HLSSettings.MasterPlaylistName = "index.m3u8"
		}, "would overwrite"},
		{"output base traversal", func(j *protocol.Job) { j.OutputBase = "../out" }, "escapes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := basicJob("job-x")
			c.mod(job)
			_, err := Resolve(job, root)
			var je *JobError
			if !errors.As(err, &je) {
				t.Fatalf("want *JobError, got %v", err)
			}
			if je.Retryable {
				t.Errorf("invalid job must not be retryable: %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestResolveNeverEscapesRoot(t *testing.T) {
	// "/etc/passwd" is not an escape: a leading slash means the share root.
	root := testRoot()
	for _, p := range []string{"/etc/passwd", "/mnt/nas/../etc/passwd", "a/./b/../c", "./x", "x/"} {
		job := basicJob("job-y")
		job.Input.SourceURL = p
		rj, err := Resolve(job, root)
		if err != nil {
			t.Errorf("%q: %v", p, err)
			continue
		}
		rel, err := filepath.Rel(root, rj.InputPath)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			t.Errorf("%q resolved to %q, outside %q", p, rj.InputPath, root)
		}
	}
}

func TestResolveConfigErrorsAreRetryable(t *testing.T) {
	for _, root := range []string{"", "relative/nas"} {
		_, err := Resolve(basicJob("job-z"), root)
		if err == nil || !IsRetryable(err) {
			t.Errorf("root %q: want retryable error, got %v", root, err)
		}
	}
	if _, err := Resolve(nil, testRoot()); err == nil || IsRetryable(err) {
		t.Errorf("nil job: want non-retryable error, got %v", err)
	}
}

func TestCleanShareRel(t *testing.T) {
	cases := []struct {
		in, want string // want "" = error
	}{
		{"movies/a.mkv", "movies/a.mkv"},
		{"/movies/a.mkv", "movies/a.mkv"},
		{`\movies\a.mkv`, "movies/a.mkv"},
		{`movies\sub/a.mkv`, "movies/sub/a.mkv"},
		{"movies//a.mkv", "movies/a.mkv"},
		{"a/b/../c", "a/c"},
		{"/", "."},
		{".", "."},
		{"../a", ""},
		{"a/../../b", ""},
		{`..\a`, ""},
		{"//server/share", ""},
		{`\\server\share`, ""},
		{"C:/x", ""},
		{"c:", ""},
	}
	for _, c := range cases {
		got, err := cleanShareRel(c.in)
		if c.want == "" {
			if err == nil {
				t.Errorf("cleanShareRel(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil || got != filepath.FromSlash(c.want) {
			t.Errorf("cleanShareRel(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestShareURL(t *testing.T) {
	root := testRoot()
	j := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	cases := []struct {
		abs, want string
		ok        bool
	}{
		{j("processed/movie/master.m3u8"), "/processed/movie/master.m3u8", true},
		{j("a b/c.m3u8"), "/a b/c.m3u8", true},
		{root, "/", true},
		{root + string(filepath.Separator), "/", true},
		{filepath.Dir(root), "", false},
		{filepath.Join(filepath.Dir(root), "other", "x"), "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, err := ShareURL(root, c.abs)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("ShareURL(%q) = %q, %v; want %q ok=%v", c.abs, got, err, c.want, c.ok)
		}
	}
}

func TestCommonParent(t *testing.T) {
	root := testRoot()
	j := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	cases := []struct {
		dirs []string
		want string
	}{
		{[]string{j("a/b/720p")}, j("a/b")},
		{[]string{j("a/b/720p"), j("a/b/480p")}, j("a/b")},
		{[]string{j("a/x/1"), j("a/y")}, j("a")},
		{[]string{j("a/x/1"), j("b/y/2")}, root},
		{[]string{j("top")}, root},
	}
	for _, c := range cases {
		if got := commonParent(c.dirs); got != c.want {
			t.Errorf("commonParent(%v) = %q, want %q", c.dirs, got, c.want)
		}
	}
}

func TestParseBitrate(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"2500k", 2_500_000}, {"2500K", 2_500_000}, {"5M", 5_000_000}, {"5m", 5_000_000},
		{"2.5M", 2_500_000}, {"800000", 800_000}, {" 1M ", 1_000_000}, {"64k", 64_000}, {"100M", 100_000_000},
		{"63k", 0}, {"101M", 0}, {"", 0}, {"5 M", 0}, {"1e6", 0}, {"5Mbps", 0}, {"NaN", 0}, {".5M", 0},
	}
	for _, c := range cases {
		got, err := parseBitrate(c.in, minVideoBitrate, maxVideoBitrate)
		if c.want == 0 {
			if err == nil {
				t.Errorf("parseBitrate(%q) = %d, want error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("parseBitrate(%q) = %d, %v; want %d", c.in, got, err, c.want)
		}
	}
}
