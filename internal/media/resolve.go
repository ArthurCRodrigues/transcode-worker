package media

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// Limits enforced by Resolve. They are generous for a home setup and exist
// to catch typos ("5000M") and hostile jobs, not to second-guess users.
const (
	MaxOutputs        = 8
	minVideoBitrate   = 64_000
	maxVideoBitrate   = 100_000_000
	minAudioBitrate   = 16_000
	maxAudioBitrate   = 1_000_000
	minSegmentTime    = 1
	maxSegmentTime    = 60
	maxAudioChannels  = 8
	segmentTypeMPEGTS = "mpegts"
	segmentTypeFMP4   = "fmp4"
)

// resolutionHeights maps Output.Resolution labels to target heights (for
// portrait sources: widths; the label always names the short side).
// 0 means "keep the source size".
var resolutionHeights = map[string]int{
	"2160p": 2160, "4k": 2160, "1440p": 1440, "1080p": 1080, "720p": 720,
	"480p": 480, "360p": 360, "240p": 240, "source": 0,
}

// audioCodecs is the audio allow-list: encoders built into every ffmpeg
// build whose output is legal in HLS.
var audioCodecs = map[string]bool{"aac": true, "ac3": true, "eac3": true}

var bitratePattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)([kKmM]?)$`)

// parseBitrate parses "2500k", "5M", "800000" or "2.5m" into bits/s.
func parseBitrate(s string, lo, hi int) (int, error) {
	m := bitratePattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("invalid bitrate %q (want e.g. 2500k or 5M)", s)
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid bitrate %q", s)
	}
	switch m[2] {
	case "k", "K":
		v *= 1e3
	case "m", "M":
		v *= 1e6
	}
	if math.IsNaN(v) || v < float64(lo) || v > float64(hi) {
		return 0, fmt.Errorf("bitrate %q out of range %s-%s", s, formatBitrate(lo), formatBitrate(hi))
	}
	return int(math.Round(v)), nil
}

func formatBitrate(bps int) string {
	if bps >= 1_000_000 && bps%1_000_000 == 0 {
		return strconv.Itoa(bps/1_000_000) + "M"
	}
	return strconv.Itoa(bps/1000) + "k"
}

// normalizeCodec maps Output.Codec to a codec family ("h264", "hevc") or an
// allow-listed encoder name. An empty codec means "h264".
func normalizeCodec(s string) (string, error) {
	c := strings.ToLower(strings.TrimSpace(s))
	switch c {
	case "", "h264", "avc", "x264":
		return "h264", nil
	case "hevc", "h265", "x265":
		return "hevc", nil
	}
	if _, _, ok := encoderInfo(c); ok {
		return c, nil
	}
	return "", fmt.Errorf("unsupported codec %q (want h264, hevc or an encoder such as libx264, h264_nvenc)", s)
}

func badJob(format string, args ...any) *JobError {
	return &JobError{Retryable: false, Msg: "invalid job: " + fmt.Sprintf(format, args...)}
}

// Resolve validates the job (job_id, outputs, bitrates, resolutions, codecs
// allow-list, segment settings, unique dest dirs) and maps share-relative paths
// into nasRoot, rejecting anything that escapes it. Pure: no filesystem access.
// Invalid jobs return a *JobError with Retryable=false.
func Resolve(job *protocol.Job, nasRoot string) (*ResolvedJob, error) {
	if job == nil {
		return nil, badJob("empty job")
	}
	if nasRoot == "" || !filepath.IsAbs(nasRoot) {
		// A worker configuration problem, not the job's fault.
		return nil, &JobError{Retryable: true, Msg: fmt.Sprintf("NAS mount path %q is not an absolute path", nasRoot)}
	}
	root := filepath.Clean(nasRoot)
	if err := protocol.ValidateJobID(job.JobID); err != nil {
		return nil, badJob("%v", err)
	}
	rj := &ResolvedJob{Job: job, NASRoot: root}

	var err error
	if rj.InputPath, err = sharePath(root, job.Input.SourceURL, false); err != nil {
		return nil, badJob("input.source_url: %v", err)
	}

	switch n := len(job.Outputs); {
	case n == 0:
		return nil, badJob("no outputs")
	case n > MaxOutputs:
		return nil, badJob("%d outputs, at most %d allowed", n, MaxOutputs)
	}

	rj.SegmentTime = job.SegmentTimeOrDefault()
	if job.HLSSettings.SegmentTime < 0 || rj.SegmentTime < minSegmentTime || rj.SegmentTime > maxSegmentTime {
		return nil, badJob("hls_settings.segment_time %d out of range %d-%d", job.HLSSettings.SegmentTime, minSegmentTime, maxSegmentTime)
	}
	switch st := strings.ToLower(strings.TrimSpace(job.SegmentTypeOrDefault())); st {
	case segmentTypeMPEGTS, segmentTypeFMP4:
		rj.SegmentType = st
	default:
		return nil, badJob("hls_settings.segment_type %q (want mpegts or fmp4)", job.HLSSettings.SegmentType)
	}
	master := job.MasterPlaylistNameOrDefault()
	if err := validateFileName(master); err != nil || !strings.HasSuffix(strings.ToLower(master), ".m3u8") {
		return nil, badJob("hls_settings.master_playlist_name %q must be a plain file name ending in .m3u8", master)
	}
	rj.AudioChannels = job.AudioChannelsOrDefault()
	if rj.AudioChannels != -1 && (rj.AudioChannels < 1 || rj.AudioChannels > maxAudioChannels) {
		return nil, badJob("audio_config.channels %d (want 1-%d, or -1 to keep the source layout)", rj.AudioChannels, maxAudioChannels)
	}

	for i := range job.Outputs {
		o := job.Outputs[i]
		ro := ResolvedOutput{Index: i, Output: o}
		label := strings.ToLower(strings.TrimSpace(o.Resolution))
		h, ok := resolutionHeights[label]
		if !ok {
			return nil, badJob("outputs[%d].resolution %q (want 2160p/4k, 1440p, 1080p, 720p, 480p, 360p, 240p or source)", i, o.Resolution)
		}
		ro.Resolution, ro.TargetHeight = label, h
		if ro.VideoBitrate, err = parseBitrate(o.Bitrate, minVideoBitrate, maxVideoBitrate); err != nil {
			return nil, badJob("outputs[%d].bitrate: %v", i, err)
		}
		if ro.Codec, err = normalizeCodec(o.Codec); err != nil {
			return nil, badJob("outputs[%d].codec: %v", i, err)
		}
		ro.AudioCodec = strings.ToLower(strings.TrimSpace(job.AudioCodecFor(&o)))
		if !audioCodecs[ro.AudioCodec] {
			return nil, badJob("outputs[%d]: unsupported audio codec %q (want aac, ac3 or eac3)", i, job.AudioCodecFor(&o))
		}
		if ro.AudioBitrate, err = parseBitrate(job.AudioBitrateFor(&o), minAudioBitrate, maxAudioBitrate); err != nil {
			return nil, badJob("outputs[%d].audio_bitrate: %v", i, err)
		}
		if ro.DestDir, err = sharePath(root, o.DestPath, false); err != nil {
			return nil, badJob("outputs[%d].dest_path: %v", i, err)
		}
		rj.Renditions = append(rj.Renditions, ro)
	}

	// Dest dirs are swapped in and out with renames, so they must not overlap
	// each other or contain the input. Compared case-insensitively because
	// the share is often SMB, where "Movie" and "movie" are the same dir.
	for i, a := range rj.Renditions {
		if isWithin(a.DestDir, rj.InputPath) || strings.EqualFold(a.DestDir, rj.InputPath) {
			return nil, badJob("outputs[%d].dest_path contains the input file", i)
		}
		for j := i + 1; j < len(rj.Renditions); j++ {
			b := rj.Renditions[j]
			switch {
			case strings.EqualFold(a.DestDir, b.DestDir):
				return nil, badJob("outputs[%d] and outputs[%d] have the same dest_path", i, j)
			case isWithin(a.DestDir, b.DestDir) || isWithin(b.DestDir, a.DestDir):
				return nil, badJob("outputs[%d] and outputs[%d] dest_paths are nested", i, j)
			}
		}
	}

	if job.OutputBase != "" {
		if rj.OutputBase, err = sharePath(root, job.OutputBase, true); err != nil {
			return nil, badJob("output_base: %v", err)
		}
	} else {
		rj.OutputBase = commonParent(rj.DestDirs())
	}
	rj.MasterPath = filepath.Join(rj.OutputBase, master)
	for i, r := range rj.Renditions {
		if strings.EqualFold(rj.MasterPath, filepath.Join(r.DestDir, protocol.RenditionPlaylistName)) {
			return nil, badJob("master playlist %q would overwrite outputs[%d]'s %s", master, i, protocol.RenditionPlaylistName)
		}
	}
	return rj, nil
}

// DestDirs returns the absolute rendition dirs (for the crash marker).
func (r *ResolvedJob) DestDirs() []string {
	dirs := make([]string, len(r.Renditions))
	for i, ro := range r.Renditions {
		dirs[i] = ro.DestDir
	}
	return dirs
}

// sharePath maps a job path to an absolute path inside root.
//
// Job paths are share-relative and use forward slashes; backslashes are
// accepted as separators too, on every OS, so a job means the same thing
// whichever worker runs it. One leading separator is ignored ("/movies/a.mkv"
// == "movies/a.mkv"). For compatibility, an absolute local path that is
// already inside root is accepted as is. Everything else that is absolute,
// has a volume or drive name, starts with "//" (UNC), contains ".." that
// climbs out, or names root itself (unless allowRoot) is rejected.
func sharePath(root, p string, allowRoot bool) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("path contains a NUL byte")
	}
	if strings.Contains(p, "://") {
		return "", fmt.Errorf("%q: URLs are not supported, use a path relative to the NAS share", p)
	}
	// Compatibility: an absolute local path inside the NAS mount.
	if filepath.IsAbs(p) {
		if rel, err := filepath.Rel(root, filepath.Clean(p)); err == nil && filepath.IsLocal(rel) {
			if rel == "." && !allowRoot {
				return "", fmt.Errorf("%q is the NAS root itself", p)
			}
			return filepath.Join(root, rel), nil
		}
	}
	rel, err := cleanShareRel(p)
	if err != nil {
		return "", err
	}
	if rel == "." {
		if !allowRoot {
			return "", fmt.Errorf("%q is the NAS root itself", p)
		}
		return root, nil
	}
	return filepath.Join(root, rel), nil
}

// cleanShareRel normalizes a share-relative path and returns it in OS form
// ("." for the share root). Exposed separately so tests can check the rules
// independently of the OS-specific root handling.
func cleanShareRel(p string) (string, error) {
	s := strings.ReplaceAll(p, `\`, "/")
	s = strings.TrimPrefix(s, "/")
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("%q: UNC or double-slash paths are not allowed", p)
	}
	if s == "" {
		return ".", nil
	}
	if len(s) >= 2 && s[1] == ':' && isASCIILetter(s[0]) {
		return "", fmt.Errorf("%q: drive letters are not allowed, use a path relative to the NAS share", p)
	}
	local := filepath.FromSlash(s)
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("%q escapes the NAS share", p)
	}
	return filepath.Clean(local), nil
}

func isASCIILetter(b byte) bool { return (b|0x20) >= 'a' && (b|0x20) <= 'z' }

// validateFileName accepts a plain, portable file name (no directories).
func validateFileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:*?"<>|`) {
		return fmt.Errorf("invalid file name %q", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid file name %q", name)
		}
	}
	if !filepath.IsLocal(name) {
		return fmt.Errorf("invalid file name %q", name)
	}
	return nil
}

// isWithin reports whether path is strictly inside dir (case-insensitive,
// both already cleaned and absolute).
func isWithin(dir, path string) bool {
	rel, err := filepath.Rel(strings.ToLower(dir), strings.ToLower(path))
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// commonParent returns the deepest directory containing the parent of every
// dir. dirs are absolute, cleaned and inside the same root.
func commonParent(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	common := filepath.Dir(dirs[0])
	for _, d := range dirs[1:] {
		p := filepath.Dir(d)
		for common != p && !isWithin(common, p) {
			next := filepath.Dir(common)
			if next == common {
				break
			}
			common = next
		}
	}
	return common
}

// ShareURL converts an absolute path under nasRoot into a share-relative URL:
// "/processed/movie/master.m3u8" (forward slashes, leading slash).
func ShareURL(nasRoot, abs string) (string, error) {
	if nasRoot == "" || abs == "" {
		return "", fmt.Errorf("share url: empty path")
	}
	rel, err := filepath.Rel(filepath.Clean(nasRoot), filepath.Clean(abs))
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return "", fmt.Errorf("share url: %q is outside the NAS root %q", abs, nasRoot)
	}
	if rel == "." {
		return "/", nil
	}
	return "/" + filepath.ToSlash(rel), nil
}
