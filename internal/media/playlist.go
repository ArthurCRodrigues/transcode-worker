package media

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// masterEntry is one #EXT-X-STREAM-INF line of the master playlist.
type masterEntry struct {
	Bandwidth        int // peak bits/s (video + audio)
	AverageBandwidth int // 0 = omit
	Width, Height    int // 0 = omit RESOLUTION
	URI              string
}

// masterPlaylist renders the master playlist, highest bandwidth first.
// CODECS is deliberately omitted: a wrong value makes strict players refuse
// the stream, while a missing one only costs them a probe.
func masterPlaylist(entries []masterEntry, segmentType string) []byte {
	sorted := slices.Clone(entries)
	slices.SortStableFunc(sorted, func(a, b masterEntry) int { return cmp.Compare(b.Bandwidth, a.Bandwidth) })
	version := 3
	if segmentType == segmentTypeFMP4 {
		version = 7
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-INDEPENDENT-SEGMENTS\n", version)
	for _, e := range sorted {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d", e.Bandwidth)
		if e.AverageBandwidth > 0 {
			fmt.Fprintf(&b, ",AVERAGE-BANDWIDTH=%d", e.AverageBandwidth)
		}
		if e.Width > 0 && e.Height > 0 {
			fmt.Fprintf(&b, ",RESOLUTION=%dx%d", e.Width, e.Height)
		}
		b.WriteString("\n" + e.URI + "\n")
	}
	return []byte(b.String())
}

// targetDims mirrors scaleFilter: the size ffmpeg produces for a source of
// srcW x srcH (displayed) and a target label height. 0, 0 when unknown.
func targetDims(srcW, srcH, target int) (w, h int) {
	if srcW <= 0 || srcH <= 0 {
		return 0, 0
	}
	if target <= 0 {
		return srcW &^ 1, srcH &^ 1
	}
	// ffmpeg's "-2": av_rescale(other, in_this, in_other*2)*2, rounding to nearest.
	rescale := func(v, num, den int) int { return int((int64(v)*int64(num) + int64(den)) / (2 * int64(den)) * 2) }
	if srcW >= srcH {
		h = min(target, srcH) &^ 1
		return rescale(h, srcW, srcH), h
	}
	w = min(target, srcW) &^ 1
	return w, rescale(w, srcH, srcW)
}

// mediaPlaylist is the part of a rendition playlist the worker checks.
type mediaPlaylist struct {
	Segments []mediaSegment
	InitURI  string // fmp4 #EXT-X-MAP
	Ended    bool   // #EXT-X-ENDLIST present
}

type mediaSegment struct {
	URI      string
	Duration float64 // seconds
}

// parseMediaPlaylist reads the playlists ffmpeg's hls muxer writes.
func parseMediaPlaylist(data []byte) (*mediaPlaylist, error) {
	pl := &mediaPlaylist{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	first, dur := true, -1.0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if first {
			if line != "#EXTM3U" {
				return nil, fmt.Errorf("not an HLS playlist")
			}
			first = false
			continue
		}
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, fmt.Errorf("bad EXTINF %q", line)
			}
			dur = f
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			_, uri, ok := strings.Cut(line, `URI="`)
			if !ok {
				return nil, fmt.Errorf("bad EXT-X-MAP %q", line)
			}
			pl.InitURI, _, _ = strings.Cut(uri, `"`)
		case line == "#EXT-X-ENDLIST":
			pl.Ended = true
		case strings.HasPrefix(line, "#"):
		default:
			if dur < 0 {
				return nil, fmt.Errorf("segment %q without EXTINF", line)
			}
			pl.Segments = append(pl.Segments, mediaSegment{URI: line, Duration: dur})
			dur = -1
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if first {
		return nil, fmt.Errorf("empty playlist")
	}
	return pl, nil
}

// renditionStats is what verifyRendition learns from a finished rendition.
type renditionStats struct {
	Segments     int
	Bytes        int64 // all files of the rendition
	PeakBitrate  int   // max over segments of size*8/duration
	AvgBitrate   int   // total segment bits / total duration
	SegmentFiles []string
}

// verifyRendition checks that ffmpeg left a complete rendition in dir: a
// finished playlist whose segments (and init segment) all exist and are not
// empty. It also measures the real bitrates for the master playlist.
func verifyRendition(dir string) (*renditionStats, error) {
	data, err := os.ReadFile(filepath.Join(dir, protocol.RenditionPlaylistName))
	if err != nil {
		return nil, err
	}
	pl, err := parseMediaPlaylist(data)
	if err != nil {
		return nil, err
	}
	if !pl.Ended {
		return nil, fmt.Errorf("playlist has no #EXT-X-ENDLIST (encode did not finish)")
	}
	if len(pl.Segments) == 0 {
		return nil, fmt.Errorf("playlist lists no segments")
	}
	st := &renditionStats{Segments: len(pl.Segments)}
	size := func(uri string) (int64, error) {
		if !filepath.IsLocal(uri) || strings.ContainsAny(uri, `/\`) {
			return 0, fmt.Errorf("unexpected segment URI %q", uri)
		}
		fi, err := os.Stat(filepath.Join(dir, uri))
		if err != nil {
			return 0, err
		}
		if fi.Size() == 0 {
			return 0, fmt.Errorf("segment %s is empty", uri)
		}
		return fi.Size(), nil
	}
	if pl.InitURI != "" {
		if _, err := size(pl.InitURI); err != nil {
			return nil, err
		}
	}
	var bits, secs float64
	for _, s := range pl.Segments {
		n, err := size(s.URI)
		if err != nil {
			return nil, err
		}
		bits += float64(n) * 8
		secs += s.Duration
		if s.Duration >= 0.5 { // tiny tail segments give meaningless peaks
			st.PeakBitrate = max(st.PeakBitrate, int(float64(n)*8/s.Duration))
		}
		st.SegmentFiles = append(st.SegmentFiles, s.URI)
	}
	if secs > 0 {
		st.AvgBitrate = int(bits / secs)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			st.Bytes += fi.Size()
		}
	}
	return st, nil
}
