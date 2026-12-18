package fakeorch

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

//go:embed dashboard.html
var dashboardHTML []byte

// Admin API (unauthenticated: this is a dev/test tool on a trusted LAN):
//
//	POST   /admin/jobs          protocol.Job (job_id optional)   -> 201 {"job_id"}
//	POST   /admin/jobs/quick    QuickJob                         -> 201 {"job_id"}
//	GET    /admin/state         State (full histories)
//	GET    /admin/summary       Summary (compact, script friendly)
//	GET    /admin/sources       video files found under NASRoot
//	POST   /admin/restart       ?lose_assignments=true
//	GET    /admin/faults        current faults
//	PUT    /admin/faults        {"sync": Fault, ...} replaces all faults
//	DELETE /admin/faults        clears faults
//	GET    /                    dashboard
func (s *Server) adminRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /admin/jobs", s.adminEnqueue)
	m.HandleFunc("POST /admin/jobs/quick", s.adminQuick)
	m.HandleFunc("GET /admin/state", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Snapshot())
	})
	m.HandleFunc("GET /admin/summary", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Summary())
	})
	m.HandleFunc("GET /admin/sources", s.adminSources)
	m.HandleFunc("POST /admin/restart", func(w http.ResponseWriter, r *http.Request) {
		lose, _ := strconv.ParseBool(r.URL.Query().Get("lose_assignments"))
		if lose {
			s.RestartAndLoseAssignments()
		} else {
			s.Restart()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lost_assignments": lose})
	})
	m.HandleFunc("GET /admin/faults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.Faults())
	})
	m.HandleFunc("PUT /admin/faults", func(w http.ResponseWriter, r *http.Request) {
		var f map[Endpoint]Fault
		if err := decodeAdmin(r, &f); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
			return
		}
		if err := s.SetFaults(f); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, s.Faults())
	})
	m.HandleFunc("DELETE /admin/faults", func(w http.ResponseWriter, _ *http.Request) {
		s.ClearFaults()
		writeJSON(w, http.StatusOK, s.Faults())
	})
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(dashboardHTML)
	})
}

func decodeAdmin(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func (s *Server) adminEnqueue(w http.ResponseWriter, r *http.Request) {
	var job protocol.Job
	if err := decodeAdmin(r, &job); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
		return
	}
	s.respondEnqueue(w, job)
}

func (s *Server) respondEnqueue(w http.ResponseWriter, job protocol.Job) {
	id, err := s.Enqueue(job)
	switch {
	case errors.Is(err, ErrDuplicateJob):
		writeJSON(w, http.StatusConflict, errorBody(err.Error()))
	case err != nil:
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
	default:
		writeJSON(w, http.StatusCreated, map[string]string{"job_id": id})
	}
}

// QuickJob is the short form accepted by POST /admin/jobs/quick.
type QuickJob struct {
	JobID       string   `json:"job_id,omitempty"`       // default: <basename>-<n>
	Source      string   `json:"source"`                 // share-relative, e.g. "movies/a.mkv"
	Renditions  []string `json:"renditions,omitempty"`   // default 1080p,720p,480p
	Codec       string   `json:"codec,omitempty"`        // default h264
	SegmentTime int      `json:"segment_time,omitempty"` // default: worker default (6)
	SegmentType string   `json:"segment_type,omitempty"` // mpegts (default) | fmp4
	OutputDir   string   `json:"output_dir,omitempty"`   // default "processed"
}

// DefaultBitrates are the video bitrates used for quick jobs.
var DefaultBitrates = map[string]string{
	"2160p": "14000k", "4k": "14000k", "1440p": "9000k", "1080p": "5000k",
	"720p": "2800k", "480p": "1400k", "360p": "800k", "240p": "400k", "source": "5000k",
}

// BuildQuickJob expands a QuickJob into a full protocol.Job: renditions go to
// <output_dir>/<basename>/<resolution> and the master playlist to
// <output_dir>/<basename>/master.m3u8.
func BuildQuickJob(q QuickJob) (protocol.Job, error) {
	src := strings.Trim(path.Clean("/"+strings.ReplaceAll(q.Source, "\\", "/")), "/")
	if q.Source == "" || src == "" || src == "." {
		return protocol.Job{}, errors.New("source is required")
	}
	if len(q.Renditions) == 0 {
		q.Renditions = []string{"1080p", "720p", "480p"}
	}
	if q.Codec == "" {
		q.Codec = "h264"
	}
	if q.OutputDir == "" {
		q.OutputDir = "processed"
	}
	outDir := strings.Trim(path.Clean("/"+q.OutputDir), "/")
	base := SafeName(strings.TrimSuffix(path.Base(src), path.Ext(src)))
	job := protocol.Job{
		JobID:       q.JobID,
		MovieID:     base,
		Input:       protocol.Input{SourceURL: src},
		OutputBase:  path.Join(outDir, base),
		HLSSettings: protocol.HLSSettings{SegmentTime: q.SegmentTime, SegmentType: q.SegmentType},
	}
	seen := map[string]bool{}
	for _, res := range q.Renditions {
		res = strings.ToLower(strings.TrimSpace(res))
		br, ok := DefaultBitrates[res]
		if !ok {
			return protocol.Job{}, fmt.Errorf("unknown resolution %q", res)
		}
		if seen[res] {
			return protocol.Job{}, fmt.Errorf("duplicate resolution %q", res)
		}
		seen[res] = true
		job.Outputs = append(job.Outputs, protocol.Output{
			Resolution: res, Bitrate: br, Codec: q.Codec, DestPath: path.Join(outDir, base, res),
		})
	}
	return job, nil
}

// SafeName turns s into something valid as (part of) a job id.
func SafeName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			b[i] = '-'
		}
	}
	out := strings.TrimLeft(string(b), ".-_")
	if out == "" {
		out = "job"
	}
	if len(out) > 100 {
		out = out[:100]
	}
	return out
}

func (s *Server) adminQuick(w http.ResponseWriter, r *http.Request) {
	var q QuickJob
	if err := decodeAdmin(r, &q); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
		return
	}
	job, err := BuildQuickJob(q)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(err.Error()))
		return
	}
	if s.opts.NASRoot != "" {
		p, err := shareToLocal(s.opts.NASRoot, job.Input.SourceURL)
		if err == nil {
			var st os.FileInfo
			if st, err = os.Stat(p); err == nil && !st.Mode().IsRegular() {
				err = errors.New("not a regular file")
			}
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(fmt.Sprintf("source %q not found on the NAS: %v", job.Input.SourceURL, err)))
			return
		}
	}
	if job.JobID == "" {
		s.mu.Lock()
		for {
			s.seq++
			id := fmt.Sprintf("%s-%d", job.MovieID, s.seq)
			if _, ok := s.jobs[id]; !ok {
				job.JobID = id
				break
			}
		}
		s.mu.Unlock()
	}
	s.respondEnqueue(w, job)
}

// Summary is a compact overview for scripts (GET /admin/summary).
type Summary struct {
	Workers      int      `json:"workers"`
	WorkersIdle  int      `json:"workers_idle"`
	JobsTotal    int      `json:"jobs_total"`
	Queued       int      `json:"queued"`
	Assigned     int      `json:"assigned"`
	Completed    int      `json:"completed"`
	Failed       int      `json:"failed"`
	Dead         int      `json:"dead"`
	AllTerminal  bool     `json:"all_terminal"`
	Violations   int      `json:"violations"`
	NASLeftovers []string `json:"nas_leftovers"`
}

// Summary computes the compact overview (and scans NASRoot for leftovers).
func (s *Server) Summary() Summary {
	st := s.Snapshot()
	sum := Summary{Workers: len(st.Workers), JobsTotal: len(st.Jobs), Violations: len(st.Violations), NASLeftovers: []string{}}
	for _, w := range st.Workers {
		if w.Status == protocol.StatusIdle {
			sum.WorkersIdle++
		}
	}
	c := st.CountByState()
	sum.Queued, sum.Assigned, sum.Completed, sum.Failed, sum.Dead = c[JobQueued], c[JobAssigned], c[JobCompleted], c[JobFailed], c[JobDead]
	sum.AllTerminal = st.AllTerminal()
	if s.opts.NASRoot != "" {
		if l, err := FindLeftovers(s.opts.NASRoot); err == nil && l != nil {
			sum.NASLeftovers = l
		}
	}
	return sum
}

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".mov": true, ".avi": true, ".m4v": true, ".webm": true,
	".mpg": true, ".mpeg": true, ".wmv": true, ".flv": true, ".m2ts": true, ".mts": true,
}

// adminSources lists video files on the NAS (for the dashboard's form),
// skipping HLS output directories.
func (s *Server) adminSources(w http.ResponseWriter, _ *http.Request) {
	out := []string{}
	if s.opts.NASRoot != "" {
		root := s.opts.NASRoot
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if len(out) >= 500 {
				return fs.SkipAll
			}
			if err != nil {
				return nil // unreadable entry: skip it
			}
			if d.IsDir() {
				depth := strings.Count(rel(root, p), "/")
				if p != root && (strings.HasPrefix(d.Name(), ".") || IsLeftoverName(d.Name()) || depth >= 4 || hasPlaylist(p)) {
					return fs.SkipDir
				}
				return nil
			}
			if videoExts[strings.ToLower(filepath.Ext(p))] {
				out = append(out, rel(root, p))
			}
			return nil
		})
	}
	sort.Strings(out)
	writeJSON(w, http.StatusOK, out)
}

func hasPlaylist(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "*.m3u8"))
	return len(m) > 0
}
