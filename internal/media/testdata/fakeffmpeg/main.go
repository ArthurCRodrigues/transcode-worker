// Command fakeffmpeg impersonates ffmpeg and ffprobe for the media package
// tests. It is cross-platform and picks its behaviour from its own file name
// (tests copy the binary under several names), so tests can run in parallel
// without environment variables:
//
//	ffprobe-ok         JSON for a 10 s 1920x1080 video with audio
//	ffprobe-noaudio    same without audio
//	ffprobe-novideo    audio only
//	ffprobe-hang       never answers
//	ffmpeg-ok          a few progress blocks, then valid HLS output, exit 0
//	ffmpeg-flood       ~1 MiB of '\r'-separated stderr, a 256 KiB line and
//	                   5000 progress blocks on stdout, then valid output
//	ffmpeg-fail        an error on stderr, exit 1
//	ffmpeg-hang        one progress block, then hangs until killed
//	ffmpeg-nvencfail   fails if any argument contains "_nvenc", else like ok
//	ffmpeg-noendlist   exit 0 but the playlist is unfinished
//	ffmpeg-caps        answers -version/-encoders; test encodes succeed for
//	                   *_nvenc, hang for *_qsv and fail for everything else
//
// Every invocation appends its arguments (one JSON array per line) to
// <binary>.args so tests can inspect what was run.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	exe, _ := os.Executable()
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	logArgs(exe)
	tool, mode, _ := strings.Cut(name, "-")
	if tool == "ffprobe" {
		os.Exit(probe(mode))
	}
	os.Exit(ffmpeg(mode, os.Args[1:]))
}

func logArgs(exe string) {
	if exe == "" {
		return
	}
	b, _ := json.Marshal(os.Args[1:])
	f, err := os.OpenFile(exe+".args", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

const probeVideo = `{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"pix_fmt":"yuv420p10le","disposition":{"attached_pic":0}}`
const probeAudio = `{"index":1,"codec_type":"audio","codec_name":"aac","channels":6}`

func probe(mode string) int {
	switch mode {
	case "ok":
		fmt.Printf(`{"streams":[%s,%s],"format":{"duration":"10.000000"}}`, probeVideo, probeAudio)
	case "noaudio":
		fmt.Printf(`{"streams":[%s],"format":{"duration":"10.000000"}}`, probeVideo)
	case "novideo":
		fmt.Printf(`{"streams":[%s],"format":{"duration":"10.000000"}}`, probeAudio)
	case "hang":
		time.Sleep(10 * time.Minute)
	default:
		fmt.Fprintln(os.Stderr, "fakeffprobe: unknown mode", mode)
		return 2
	}
	return 0
}

func ffmpeg(mode string, args []string) int {
	if mode == "caps" {
		return caps(args)
	}
	switch mode {
	case "ok", "noendlist":
		progress(5, 2_000_000)
	case "flood":
		flood()
	case "fail":
		fmt.Fprintln(os.Stderr, "[libx264 @ 0x55d0] something bad happened")
		fmt.Fprintln(os.Stderr, "Error while encoding stream #0:0: Invalid argument")
		return 1
	case "hang":
		progress(1, 1_000_000)
		time.Sleep(10 * time.Minute)
		return 0
	case "nvencfail":
		for _, a := range args {
			if strings.Contains(a, "_nvenc") {
				fmt.Fprintln(os.Stderr, "[h264_nvenc @ 0x1] Cannot load libcuda.so.1")
				return 1
			}
		}
		progress(5, 2_000_000)
	default:
		fmt.Fprintln(os.Stderr, "fakeffmpeg: unknown mode", mode)
		return 2
	}
	if err := writeOutputs(args, mode != "noendlist"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// progress writes n -progress blocks, advancing step microseconds each.
func progress(n int, step int64) {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		state := "continue"
		if i == n {
			state = "end"
		}
		fmt.Fprintf(&b, "frame=%d\nfps=25.00\nstream_0_0_q=28.0\nbitrate=N/A\ntotal_size=N/A\n"+
			"out_time_us=%d\nout_time_ms=%d\nout_time=00:00:00.000000\ndup_frames=0\ndrop_frames=0\nspeed=   2x\nprogress=%s\n",
			i*25, int64(i)*step, int64(i)*step, state)
	}
	_, _ = os.Stdout.WriteString(b.String())
}

// flood reproduces what killed the old worker: stats separated by '\r' with
// no newline (a bufio.Scanner never sees a token end and gives up at 64 KiB),
// plus a very long stdout line, plus a lot of regular progress.
func flood() {
	stat := []byte("frame=  123 fps= 25 q=28.0 size=    1024kB time=00:00:04.92 bitrate=1705.2kbits/s speed=1.02x    \r")
	buf := make([]byte, 0, 1<<20+len(stat))
	for len(buf) < 1<<20 {
		buf = append(buf, stat...)
	}
	_, _ = os.Stderr.Write(buf)
	_, _ = os.Stdout.WriteString(strings.Repeat("x", 256<<10) + "\n")
	progress(5000, 2_000)
}

// writeOutputs writes a small valid HLS rendition for every
// "-hls_segment_filename PATTERN PLAYLIST" pair in args.
func writeOutputs(args []string, finished bool) error {
	fmp4 := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-hls_segment_type":
			if i+1 < len(args) && args[i+1] == "fmp4" {
				fmp4 = true
			}
		case "-hls_segment_filename":
			if i+2 >= len(args) {
				return fmt.Errorf("fakeffmpeg: -hls_segment_filename needs a pattern and a playlist")
			}
			if err := writeRendition(args[i+1], args[i+2], fmp4, finished); err != nil {
				return err
			}
			fmp4 = false
			i += 2
		}
	}
	return nil
}

func writeRendition(pattern, playlist string, fmp4, finished bool) error {
	dir := filepath.Dir(playlist)
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	if fmp4 {
		if err := os.WriteFile(filepath.Join(dir, "init.mp4"), []byte("init"), 0o644); err != nil {
			return err
		}
		pl.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	}
	for i := range 3 {
		seg := fmt.Sprintf(pattern, i)
		if err := os.WriteFile(seg, make([]byte, 4096), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(&pl, "#EXTINF:4.000000,\n%s\n", filepath.Base(seg))
	}
	if finished {
		pl.WriteString("#EXT-X-ENDLIST\n")
	}
	return os.WriteFile(playlist, []byte(pl.String()), 0o644)
}

func caps(args []string) int {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "-version"):
		fmt.Println("ffmpeg version n7.1.1-fake Copyright (c) 2000-2025 the FFmpeg developers")
		fmt.Println("built with fake")
		return 0
	case strings.Contains(joined, "-encoders"):
		fmt.Print(`Encoders:
 V..... = Video
 A..... = Audio
 ------
 V....D libx264              libx264 H.264 / AVC / MPEG-4 AVC (codec h264)
 V....D libx264rgb           libx264 H.264 RGB (codec h264)
 V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)
 V....D hevc_nvenc           NVIDIA NVENC hevc encoder (codec hevc)
 V..... h264_qsv             H.264 (Intel Quick Sync Video acceleration) (codec h264)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 V....D hevc_vaapi           H.265/HEVC (VAAPI) (codec hevc)
 V....D av1_nvenc            NVIDIA NVENC av1 encoder (codec av1)
 A....D aac                  AAC (Advanced Audio Coding) (codec aac)
`)
		return 0
	case strings.Contains(joined, "_nvenc"):
		return 0
	case strings.Contains(joined, "_qsv"):
		time.Sleep(10 * time.Minute)
		return 0
	}
	fmt.Fprintln(os.Stderr, "[AVHWDeviceContext @ 0x1] No VA display found for device /dev/dri/renderD128.")
	return 1
}
