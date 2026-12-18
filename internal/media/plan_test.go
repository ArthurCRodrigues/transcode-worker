package media

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func scaleArg(h string) string {
	return "scale=w='if(gte(iw,ih),-2,trunc(min(" + h + ",iw)/2)*2)':h='if(gte(iw,ih),trunc(min(" + h + ",ih)/2)*2,-2)'"
}

const sourceScale = "scale=w='trunc(iw/2)*2':h='trunc(ih/2)*2'"

func hlsArgs(dir, seg, ext string) []string {
	return []string{"-f", "hls", "-hls_time", seg, "-hls_playlist_type", "vod", "-hls_flags", "independent_segments",
		"-hls_segment_filename", filepath.ToSlash(filepath.Join(dir, "segment_%05d"+ext)), filepath.ToSlash(filepath.Join(dir, "index.m3u8"))}
}

func cat(parts ...[]string) []string { return slices.Concat(parts...) }

func TestPlanArgs(t *testing.T) {
	global := []string{"-hide_banner", "-nostdin", "-y", "-loglevel", "error", "-nostats", "-progress", "pipe:1"}
	tail := []string{"-sn", "-dn", "-map_chapters", "-1", "-max_muxing_queue_size", "1024"}
	kf := func(seg string) []string { return []string{"-force_key_frames", "expr:gte(t,n_forced*" + seg + ")"} }
	w := filepath.Join("work", "job")
	r := func(i string) string { return filepath.Join(w, "r"+i) }

	cases := []struct {
		name string
		p    plan
		want []string
	}{
		{
			name: "one output libx264 no audio",
			p: plan{Input: "/nas/in.mkv", SegmentTime: 6, SegmentType: "mpegts", AudioChannels: 2, X264Preset: "veryfast",
				Renditions: []planRendition{{Encoder: "libx264", TargetHeight: 720, VideoBitrate: 2_500_000, AudioCodec: "aac", AudioBitrate: 128_000, Dir: r("0")}}},
			want: cat(global, []string{"-i", "/nas/in.mkv", "-filter_complex", "[0:V:0]" + scaleArg("720") + ",format=yuv420p[v0]",
				"-map", "[v0]", "-c:v", "libx264", "-b:v", "2500000", "-maxrate", "2750000", "-bufsize", "5000000",
				"-preset", "veryfast", "-profile:v", "high"}, kf("6"), tail, hlsArgs(r("0"), "6", ".ts")),
		},
		{
			name: "three outputs mixed nvenc libx264 with audio",
			p: plan{Input: "/nas/in.mkv", SegmentTime: 4, SegmentType: "mpegts", HasAudio: true, AudioChannels: 2, X264Preset: "fast",
				Renditions: []planRendition{
					{Encoder: "h264_nvenc", TargetHeight: 1080, VideoBitrate: 5_000_000, AudioCodec: "aac", AudioBitrate: 192_000, Dir: r("0")},
					{Encoder: "hevc_nvenc", TargetHeight: 720, VideoBitrate: 2_000_000, AudioCodec: "aac", AudioBitrate: 128_000, Dir: r("1")},
					{Encoder: "libx264", TargetHeight: 360, VideoBitrate: 800_000, AudioCodec: "ac3", AudioBitrate: 96_000, Dir: r("2")},
				}},
			want: cat(global, []string{"-i", "/nas/in.mkv", "-filter_complex",
				"[0:V:0]split=3[s0][s1][s2];[s0]" + scaleArg("1080") + ",format=yuv420p[v0];[s1]" + scaleArg("720") +
					",format=yuv420p[v1];[s2]" + scaleArg("360") + ",format=yuv420p[v2]",
				"-map", "[v0]", "-map", "0:a:0", "-c:a", "aac", "-b:a", "192000", "-ac", "2",
				"-c:v", "h264_nvenc", "-b:v", "5000000", "-maxrate", "5500000", "-bufsize", "10000000",
				"-preset", "p5", "-rc", "vbr", "-forced-idr", "1"}, kf("4"), tail, hlsArgs(r("0"), "4", ".ts"),
				[]string{"-map", "[v1]", "-map", "0:a:0", "-c:a", "aac", "-b:a", "128000", "-ac", "2",
					"-c:v", "hevc_nvenc", "-b:v", "2000000", "-maxrate", "2200000", "-bufsize", "4000000",
					"-preset", "p5", "-rc", "vbr", "-forced-idr", "1", "-tag:v", "hvc1"}, kf("4"), tail, hlsArgs(r("1"), "4", ".ts"),
				[]string{"-map", "[v2]", "-map", "0:a:0", "-c:a", "ac3", "-b:a", "96000", "-ac", "2",
					"-c:v", "libx264", "-b:v", "800000", "-maxrate", "880000", "-bufsize", "1600000",
					"-preset", "fast", "-profile:v", "high"}, kf("4"), tail, hlsArgs(r("2"), "4", ".ts")),
		},
		{
			name: "vaapi uploads and sets the device; source keeps size",
			p: plan{Input: "/nas/in.mkv", SegmentTime: 6, SegmentType: "mpegts", HasAudio: true, AudioChannels: -1, VAAPIDevice: "/dev/dri/renderD128",
				Renditions: []planRendition{
					{Encoder: "h264_vaapi", TargetHeight: 0, VideoBitrate: 4_000_000, AudioCodec: "aac", AudioBitrate: 128_000, Dir: r("0")},
					{Encoder: "hevc_qsv", TargetHeight: 480, VideoBitrate: 1_000_000, AudioCodec: "aac", AudioBitrate: 128_000, Dir: r("1")},
				}},
			want: cat(global, []string{"-vaapi_device", "/dev/dri/renderD128", "-i", "/nas/in.mkv", "-filter_complex",
				"[0:V:0]split=2[s0][s1];[s0]" + sourceScale + ",format=nv12,hwupload[v0];[s1]" + scaleArg("480") + ",format=nv12[v1]",
				"-map", "[v0]", "-map", "0:a:0", "-c:a", "aac", "-b:a", "128000",
				"-c:v", "h264_vaapi", "-b:v", "4000000", "-maxrate", "4400000", "-bufsize", "8000000"}, kf("6"), tail, hlsArgs(r("0"), "6", ".ts"),
				[]string{"-map", "[v1]", "-map", "0:a:0", "-c:a", "aac", "-b:a", "128000",
					"-c:v", "hevc_qsv", "-b:v", "1000000", "-maxrate", "1100000", "-bufsize", "2000000",
					"-preset", "medium", "-forced_idr", "1", "-tag:v", "hvc1"}, kf("6"), tail, hlsArgs(r("1"), "6", ".ts")),
		},
		{
			name: "fmp4 with max threads",
			p: plan{Input: `/nas/in.mp4`, SegmentTime: 2, SegmentType: "fmp4", AudioChannels: 2, MaxThreads: 3, X264Preset: "veryfast",
				Renditions: []planRendition{{Encoder: "libx265", TargetHeight: 2160, VideoBitrate: 12_000_000, AudioCodec: "aac", AudioBitrate: 128_000, Dir: r("0")}}},
			want: cat(global, []string{"-filter_complex_threads", "3", "-threads", "3", "-i", "/nas/in.mp4", "-filter_complex",
				"[0:V:0]" + scaleArg("2160") + ",format=yuv420p[v0]",
				"-map", "[v0]", "-c:v", "libx265", "-b:v", "12000000", "-maxrate", "13200000", "-bufsize", "24000000",
				"-preset", "veryfast", "-x265-params", "log-level=error", "-tag:v", "hvc1"}, kf("2"), tail,
				[]string{"-threads", "3", "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod", "-hls_flags", "independent_segments",
					"-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4",
					"-hls_segment_filename", filepath.ToSlash(filepath.Join(r("0"), "segment_%05d.m4s")), filepath.ToSlash(filepath.Join(r("0"), "index.m3u8"))}),
		},
		{
			name: "interlaced source is deinterlaced once, before the split",
			p: plan{Input: "/in", SegmentTime: 6, SegmentType: "mpegts", Deinterlace: true, AudioChannels: 2, X264Preset: "veryfast",
				Renditions: []planRendition{
					{Encoder: "libx264", TargetHeight: 1080, VideoBitrate: 5_000_000, Dir: r("0")},
					{Encoder: "libx264", TargetHeight: 540, VideoBitrate: 1_500_000, Dir: r("1")},
				}},
			want: cat(global, []string{"-i", "/in", "-filter_complex",
				"[0:V:0]bwdif=mode=send_frame:deint=interlaced,split=2[s0][s1];[s0]" + scaleArg("1080") + ",format=yuv420p[v0];[s1]" +
					scaleArg("540") + ",format=yuv420p[v1]",
				"-map", "[v0]", "-c:v", "libx264", "-b:v", "5000000", "-maxrate", "5500000", "-bufsize", "10000000",
				"-preset", "veryfast", "-profile:v", "high"}, kf("6"), tail, hlsArgs(r("0"), "6", ".ts"),
				[]string{"-map", "[v1]", "-c:v", "libx264", "-b:v", "1500000", "-maxrate", "1650000", "-bufsize", "3000000",
					"-preset", "veryfast", "-profile:v", "high"}, kf("6"), tail, hlsArgs(r("1"), "6", ".ts")),
		},
		{
			name: "videotoolbox, amf and v4l2m2m flags",
			p: plan{Input: "/in", SegmentTime: 6, SegmentType: "mpegts", AudioChannels: 2,
				Renditions: []planRendition{
					{Encoder: "h264_videotoolbox", TargetHeight: 1080, VideoBitrate: 5_000_000, Dir: r("0")},
					{Encoder: "h264_amf", TargetHeight: 720, VideoBitrate: 3_000_000, Dir: r("1")},
					{Encoder: "h264_v4l2m2m", TargetHeight: 480, VideoBitrate: 1_000_000, Dir: r("2")},
				}},
			want: cat(global, []string{"-i", "/in", "-filter_complex",
				"[0:V:0]split=3[s0][s1][s2];[s0]" + scaleArg("1080") + ",format=yuv420p[v0];[s1]" + scaleArg("720") +
					",format=yuv420p[v1];[s2]" + scaleArg("480") + ",format=yuv420p[v2]",
				"-map", "[v0]", "-c:v", "h264_videotoolbox", "-b:v", "5000000", "-maxrate", "5500000", "-bufsize", "10000000",
				"-realtime", "0"}, kf("6"), tail, hlsArgs(r("0"), "6", ".ts"),
				[]string{"-map", "[v1]", "-c:v", "h264_amf", "-b:v", "3000000", "-maxrate", "3300000", "-bufsize", "6000000",
					"-quality", "balanced", "-forced_idr", "1"}, kf("6"), tail, hlsArgs(r("1"), "6", ".ts"),
				[]string{"-map", "[v2]", "-c:v", "h264_v4l2m2m", "-b:v", "1000000", "-maxrate", "1100000", "-bufsize", "2000000"},
				kf("6"), tail, hlsArgs(r("2"), "6", ".ts")),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.p.args()
			if !slices.Equal(got, c.want) {
				t.Errorf("args mismatch\n got: %s\nwant: %s", strings.Join(got, " "), strings.Join(c.want, " "))
				for i := range min(len(got), len(c.want)) {
					if got[i] != c.want[i] {
						t.Errorf("first difference at %d: got %q want %q", i, got[i], c.want[i])
						break
					}
				}
			}
		})
	}
}
