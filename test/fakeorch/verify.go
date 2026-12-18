package fakeorch

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

// OutputReport summarises a verified HLS output.
type OutputReport struct {
	MasterPath string   // absolute
	Playlists  []string // absolute rendition playlists
	Segments   []string // absolute segment (and init) files
	Bytes      int64    // total size of playlists and segments
}

// VerifyJobOutput checks that a completed job's HLS output under nasRoot is
// complete and playable as far as files go:
//   - manifestURL points inside nasRoot at OutputBase/<master name>;
//   - the master playlist starts with #EXTM3U and lists >= 1 variant, each
//     with BANDWIDTH, each resolving to an existing rendition playlist;
//   - every Output.DestPath has index.m3u8, and the master references it;
//   - every rendition playlist is a finished VOD playlist (#EXT-X-ENDLIST)
//     with >= 1 segment, and every segment (and #EXT-X-MAP init file) exists
//     and is non-empty.
func VerifyJobOutput(nasRoot string, job *protocol.Job, manifestURL string) (*OutputReport, error) {
	if nasRoot == "" {
		return nil, errors.New("no NAS root configured")
	}
	root, err := filepath.Abs(nasRoot)
	if err != nil {
		return nil, err
	}
	if manifestURL == "" {
		return nil, errors.New("manifest_url is empty")
	}
	if want := ExpectedManifestURL(job); want != "" && path.Clean(manifestURL) != want {
		return nil, fmt.Errorf("manifest_url %q, expected %q", manifestURL, want)
	}
	master, err := shareToLocal(root, manifestURL)
	if err != nil {
		return nil, err
	}
	rep := &OutputReport{MasterPath: master}
	variants, size, err := readMaster(master)
	if err != nil {
		return nil, err
	}
	rep.Bytes += size
	for i := range variants {
		if variants[i], err = resolveRef(root, master, variants[i]); err != nil {
			return nil, fmt.Errorf("master playlist: %w", err)
		}
	}
	referenced := map[string]bool{}
	for _, v := range variants {
		referenced[v] = true
	}
	for _, o := range job.Outputs {
		pl, err := shareToLocal(root, path.Join(o.DestPath, protocol.RenditionPlaylistName))
		if err != nil {
			return nil, fmt.Errorf("output %s: %w", o.Resolution, err)
		}
		if !referenced[pl] {
			return nil, fmt.Errorf("master playlist does not reference rendition %s (%s)", o.Resolution, rel(root, pl))
		}
	}
	sort.Strings(variants)
	for _, pl := range variants {
		segs, size, err := readRendition(root, pl)
		if err != nil {
			return nil, err
		}
		rep.Playlists = append(rep.Playlists, pl)
		rep.Segments = append(rep.Segments, segs...)
		rep.Bytes += size
	}
	return rep, nil
}

// ExpectedManifestURL is where a job's master playlist must be published:
// "/" + OutputBase + "/" + master name. Without OutputBase the master goes in
// the deepest common parent directory of the outputs; that is only
// unambiguous with two or more outputs, so "" (no expectation) is returned
// for a single output without OutputBase.
func ExpectedManifestURL(job *protocol.Job) string {
	var base string
	switch {
	case job.OutputBase != "":
		base = strings.Trim(path.Clean("/"+job.OutputBase), "/")
	case len(job.Outputs) >= 2:
		dirs := make([]string, 0, len(job.Outputs))
		for _, o := range job.Outputs {
			dirs = append(dirs, strings.Trim(path.Clean("/"+o.DestPath), "/"))
		}
		base = commonParent(dirs)
	default:
		return ""
	}
	return path.Clean("/" + base + "/" + job.MasterPlaylistNameOrDefault())
}

// commonParent is the longest common directory prefix of slash-separated dirs.
func commonParent(dirs []string) string {
	parts := strings.Split(dirs[0], "/")
	for _, d := range dirs[1:] {
		p := strings.Split(d, "/")
		n := 0
		for n < len(parts) && n < len(p) && parts[n] == p[n] {
			n++
		}
		parts = parts[:n]
	}
	return strings.Join(parts, "/")
}

func shareToLocal(root, shareURL string) (string, error) {
	clean := path.Clean("/" + strings.ReplaceAll(shareURL, "\\", "/"))
	p := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	if !within(root, p) {
		return "", fmt.Errorf("%q escapes the NAS root", shareURL)
	}
	return p, nil
}

func resolveRef(root, playlist, ref string) (string, error) {
	if strings.Contains(ref, "://") || strings.HasPrefix(ref, "/") {
		return "", fmt.Errorf("reference %q must be relative", ref)
	}
	p := filepath.Join(filepath.Dir(playlist), filepath.FromSlash(ref))
	if !within(root, p) {
		return "", fmt.Errorf("reference %q escapes the NAS root", ref)
	}
	return p, nil
}

func within(root, p string) bool {
	r, err := filepath.Rel(root, p)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r)
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return filepath.ToSlash(r)
	}
	return p
}

// readMaster returns the variant URIs of a master playlist.
func readMaster(p string) ([]string, int64, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, 0, fmt.Errorf("master playlist: %w", err)
	}
	lines := playlistLines(data)
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		return nil, 0, fmt.Errorf("master playlist %s does not start with #EXTM3U", p)
	}
	var variants []string
	expectURI := false
	for _, l := range lines[1:] {
		switch {
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			if !strings.Contains(l, "BANDWIDTH=") {
				return nil, 0, fmt.Errorf("master playlist: variant without BANDWIDTH: %s", l)
			}
			expectURI = true
		case strings.HasPrefix(l, "#"):
		case expectURI:
			variants = append(variants, l)
			expectURI = false
		}
	}
	if expectURI {
		return nil, 0, errors.New("master playlist: #EXT-X-STREAM-INF without a URI")
	}
	if len(variants) == 0 {
		return nil, 0, errors.New("master playlist lists no variants")
	}
	return variants, int64(len(data)), nil
}

// readRendition checks a rendition playlist and returns its segment files.
func readRendition(root, p string) ([]string, int64, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, 0, fmt.Errorf("rendition playlist: %w", err)
	}
	name := rel(root, p)
	lines := playlistLines(data)
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		return nil, 0, fmt.Errorf("%s does not start with #EXTM3U", name)
	}
	total := int64(len(data))
	var files []string
	ended := false
	expectURI := false
	for _, l := range lines[1:] {
		switch {
		case l == "#EXT-X-ENDLIST":
			ended = true
		case strings.HasPrefix(l, "#EXT-X-MAP:"):
			uri, ok := attr(l, "URI")
			if !ok {
				return nil, 0, fmt.Errorf("%s: #EXT-X-MAP without URI", name)
			}
			files = append(files, uri)
		case strings.HasPrefix(l, "#EXTINF:"):
			expectURI = true
		case strings.HasPrefix(l, "#"):
		case expectURI:
			files = append(files, l)
			expectURI = false
		}
	}
	if !ended {
		return nil, 0, fmt.Errorf("%s is unfinished (no #EXT-X-ENDLIST)", name)
	}
	if len(files) == 0 {
		return nil, 0, fmt.Errorf("%s lists no segments", name)
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		sp, err := resolveRef(root, p, f)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", name, err)
		}
		st, err := os.Stat(sp)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: segment %s: %w", name, f, err)
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			return nil, 0, fmt.Errorf("%s: segment %s is empty or not a regular file", name, f)
		}
		total += st.Size()
		out = append(out, sp)
	}
	return out, total, nil
}

func playlistLines(data []byte) []string {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// attr extracts KEY="value" (or KEY=value) from an HLS tag line.
func attr(line, key string) (string, bool) {
	i := strings.Index(line, key+"=")
	if i < 0 {
		return "", false
	}
	v := line[i+len(key)+1:]
	if strings.HasPrefix(v, `"`) {
		v = v[1:]
		if j := strings.IndexByte(v, '"'); j >= 0 {
			return v[:j], true
		}
		return "", false
	}
	if j := strings.IndexByte(v, ','); j >= 0 {
		v = v[:j]
	}
	return v, v != ""
}

// FindLeftovers lists partial-publish artifacts under nasRoot (share-relative,
// forward slashes): "*.staging-*" and "*.old-*" entries (half-swapped
// renditions) and ".*.tmp-*" files (interrupted atomic writes). A correct
// worker leaves none once it is idle.
func FindLeftovers(nasRoot string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(nasRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if p == nasRoot {
			return nil
		}
		if IsLeftoverName(d.Name()) {
			out = append(out, rel(nasRoot, p))
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// IsLeftoverName reports whether a file or directory name looks like a
// partial-publish artifact.
func IsLeftoverName(name string) bool {
	return strings.Contains(name, ".staging-") || strings.Contains(name, ".old-") ||
		(strings.HasPrefix(name, ".") && strings.Contains(name, ".tmp-"))
}
