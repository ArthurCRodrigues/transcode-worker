package media

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// plan is everything needed to build the single ffmpeg command for a job.
type plan struct {
	Input         string
	SegmentTime   int
	SegmentType   string // "mpegts" | "fmp4"
	HasAudio      bool
	Deinterlace   bool // source is interlaced
	AudioChannels int  // -1 keeps the source layout
	MaxThreads    int
	X264Preset    string
	VAAPIDevice   string
	Renditions    []planRendition
}

type planRendition struct {
	Encoder      string
	TargetHeight int // 0 = source size
	VideoBitrate int // bits/s
	AudioCodec   string
	AudioBitrate int    // bits/s
	Dir          string // scratch output directory
}

// pixelChain is the filter tail that hands frames to an encoder of the given
// hardware family. Everything is converted to 8-bit 4:2:0, the only format
// browsers reliably play (10-bit or 4:2:2 sources otherwise produce files
// that play on desktops but not on TVs and phones).
func pixelChain(hw string) string {
	switch hw {
	case "vaapi":
		return "format=nv12,hwupload"
	case "qsv":
		return "format=nv12"
	}
	return "format=yuv420p"
}

// scaleFilter never upscales and keeps dimensions even (4:2:0 needs it).
// The resolution label names the short side, so a portrait phone video at
// "720p" becomes 720x1280, not 404x720. The decoder has already applied
// rotation metadata, so iw/ih are the displayed size.
func scaleFilter(target int) string {
	if target <= 0 {
		return "scale=w='trunc(iw/2)*2':h='trunc(ih/2)*2'"
	}
	t := strconv.Itoa(target)
	return "scale=w='if(gte(iw,ih),-2,trunc(min(" + t + ",iw)/2)*2)'" +
		":h='if(gte(iw,ih),trunc(min(" + t + ",ih)/2)*2,-2)'"
}

// deinterlaceFilter turns interlaced frames into progressive ones (browsers
// show interlaced video combed). deint=interlaced leaves frames that are not
// flagged as interlaced untouched; send_frame keeps the frame rate.
const deinterlaceFilter = "bwdif=mode=send_frame:deint=interlaced"

// filterGraph decodes the main video stream once, splits it and gives each
// rendition its own scale + pixel format branch labelled [v<i>].
func (p *plan) filterGraph() string {
	var b strings.Builder
	n := len(p.Renditions)
	src := "[0:V:0]"
	if p.Deinterlace {
		src += deinterlaceFilter + ","
	}
	branch := func(i int, in string) {
		_, hw, _ := encoderInfo(p.Renditions[i].Encoder)
		b.WriteString(in + scaleFilter(p.Renditions[i].TargetHeight) + "," + pixelChain(hw) + "[v" + strconv.Itoa(i) + "]")
	}
	if n == 1 {
		branch(0, src)
		return b.String()
	}
	b.WriteString(src + "split=" + strconv.Itoa(n))
	for i := range n {
		b.WriteString("[s" + strconv.Itoa(i) + "]")
	}
	for i := range n {
		b.WriteString(";")
		branch(i, "[s"+strconv.Itoa(i)+"]")
	}
	return b.String()
}

// encoderArgs are the per-encoder tuning flags.
func encoderArgs(enc, x264Preset string) []string {
	codec, hw, _ := encoderInfo(enc)
	var a []string
	switch {
	case enc == "libx264":
		a = []string{"-preset", x264Preset, "-profile:v", "high"}
	case enc == "libx265":
		a = []string{"-preset", x264Preset, "-x265-params", "log-level=error"}
	case hw == "nvenc":
		a = []string{"-preset", "p5", "-rc", "vbr", "-forced-idr", "1"}
	case hw == "qsv":
		a = []string{"-preset", "medium", "-forced_idr", "1"}
	case hw == "videotoolbox":
		a = []string{"-realtime", "0"}
	case hw == "amf":
		a = []string{"-quality", "balanced", "-forced_idr", "1"}
	}
	if codec == "hevc" {
		a = append(a, "-tag:v", "hvc1") // Apple players require hvc1 for HEVC
	}
	return a
}

// args builds the complete ffmpeg argument list (without the binary).
func (p *plan) args() []string {
	a := []string{"-hide_banner", "-nostdin", "-y", "-loglevel", "error", "-nostats", "-progress", "pipe:1"}
	threads := ""
	if p.MaxThreads > 0 {
		threads = strconv.Itoa(p.MaxThreads)
		a = append(a, "-filter_complex_threads", threads, "-threads", threads)
	}
	for _, r := range p.Renditions {
		if _, hw, _ := encoderInfo(r.Encoder); hw == "vaapi" {
			a = append(a, "-vaapi_device", p.VAAPIDevice)
			break
		}
	}
	a = append(a, "-i", p.Input, "-filter_complex", p.filterGraph())

	seg := strconv.Itoa(p.SegmentTime)
	for i, r := range p.Renditions {
		a = append(a, "-map", "[v"+strconv.Itoa(i)+"]")
		if p.HasAudio {
			a = append(a, "-map", "0:a:0", "-c:a", r.AudioCodec, "-b:a", strconv.Itoa(r.AudioBitrate))
			if p.AudioChannels > 0 {
				a = append(a, "-ac", strconv.Itoa(p.AudioChannels))
			}
		}
		a = append(a, "-c:v", r.Encoder,
			"-b:v", strconv.Itoa(r.VideoBitrate),
			"-maxrate", strconv.Itoa(maxrate(r.VideoBitrate)),
			"-bufsize", strconv.Itoa(2*r.VideoBitrate))
		a = append(a, encoderArgs(r.Encoder, p.X264Preset)...)
		// Keyframes at the same media times in every rendition, so segment
		// boundaries line up and players can switch quality seamlessly.
		a = append(a, "-force_key_frames", "expr:gte(t,n_forced*"+seg+")",
			"-sn", "-dn", "-map_chapters", "-1", "-max_muxing_queue_size", "1024")
		if threads != "" {
			a = append(a, "-threads", threads)
		}
		a = append(a, "-f", "hls", "-hls_time", seg, "-hls_playlist_type", "vod",
			"-hls_flags", "independent_segments")
		ext := ".ts"
		if p.SegmentType == segmentTypeFMP4 {
			ext = ".m4s"
			a = append(a, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", fmp4InitName)
		}
		// Forward slashes even on Windows: ffmpeg's HLS muxer finds the
		// playlist's directory with strrchr(path, '/'), so with backslashes
		// it writes the fMP4 init segment into its working directory instead
		// of next to the playlist. Windows accepts either separator.
		a = append(a, "-hls_segment_filename", filepath.ToSlash(filepath.Join(r.Dir, "segment_%05d"+ext)),
			filepath.ToSlash(filepath.Join(r.Dir, protocol.RenditionPlaylistName)))
	}
	return a
}

const fmp4InitName = "init.mp4"

// maxrate is the VBV peak rate for a target bitrate.
func maxrate(bps int) int { return bps + bps/10 }
