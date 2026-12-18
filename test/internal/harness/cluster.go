package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/testutil"
	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
	"github.com/ArthurCRodrigues/transcode-worker/test/chaosproxy"
	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
)

// ClusterOptions describes a home in a box: one fake orchestrator, an
// optional chaos proxy in front of it, N workers and a shared NAS dir.
type ClusterOptions struct {
	Workers      int
	WorkerBinary string
	// Root is where everything lives (NAS, worker dirs, logs). Required.
	Root string
	// NASTemplate is copied into the NAS dir (sample clips under movies/).
	NASTemplate string
	// IDPrefix names workers <prefix>1..N. Default "w".
	IDPrefix string
	// Orch configures the fake orchestrator (NASRoot and Logger are filled in).
	Orch fakeorch.Options
	// Proxy, when non-nil, puts a chaos proxy between workers and the
	// orchestrator (Target is filled in).
	Proxy *chaosproxy.Options
	// WorkerEnv applies to every worker (on top of the harness defaults).
	WorkerEnv map[string]string
	// PerWorkerEnv customises worker i (0-based).
	PerWorkerEnv func(i int, w *Worker) map[string]string
	// DontStart creates the workers without starting them.
	DontStart bool
}

// Cluster is a running ClusterOptions.
type Cluster struct {
	Root      string
	NAS       string
	Orch      *fakeorch.Server
	OrchHTTP  *httptest.Server
	Proxy     *chaosproxy.Proxy
	ProxyHTTP *httptest.Server
	// URL is the orchestrator URL the workers use (the proxy's when present).
	URL     string
	Workers []*Worker
	OrchLog string
}

// StartCluster starts everything and registers cleanup with t.
func StartCluster(t testing.TB, o ClusterOptions) *Cluster {
	t.Helper()
	if o.Root == "" {
		o.Root = t.TempDir()
	}
	if o.IDPrefix == "" {
		o.IDPrefix = "w"
	}
	c := &Cluster{Root: o.Root, NAS: filepath.Join(o.Root, "nas"), OrchLog: filepath.Join(o.Root, "orchestrator.log")}
	if err := os.MkdirAll(filepath.Join(c.NAS, "processed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if o.NASTemplate != "" {
		if err := CopyDir(o.NASTemplate, c.NAS); err != nil {
			t.Fatalf("seed NAS: %v", err)
		}
	}
	lf, err := os.Create(c.OrchLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lf.Close() })
	o.Orch.NASRoot = c.NAS
	o.Orch.Logger = slog.New(slog.NewTextHandler(lf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c.Orch = fakeorch.New(o.Orch)
	c.OrchHTTP = httptest.NewServer(c.Orch)
	c.URL = c.OrchHTTP.URL
	if o.Proxy != nil {
		po := *o.Proxy
		po.Target = c.OrchHTTP.URL
		if c.Proxy, err = chaosproxy.New(po); err != nil {
			t.Fatal(err)
		}
		c.ProxyHTTP = httptest.NewServer(c.Proxy)
		c.URL = c.ProxyHTTP.URL
	}
	// Cleanup order (LIFO): workers first, then proxy, then orchestrator.
	t.Cleanup(func() {
		c.OrchHTTP.Close()
		c.Orch.Close()
	})
	if c.ProxyHTTP != nil {
		t.Cleanup(func() {
			c.Proxy.Heal()
			c.ProxyHTTP.Close()
		})
	}
	for i := 0; i < o.Workers; i++ {
		w, err := NewWorker(WorkerSpec{
			ID:              fmt.Sprintf("%s%d", o.IDPrefix, i+1),
			Binary:          o.WorkerBinary,
			OrchestratorURL: c.URL,
			NASDir:          c.NAS,
			Dir:             filepath.Join(o.Root, fmt.Sprintf("%s%d", o.IDPrefix, i+1)),
		})
		if err != nil {
			t.Fatal(err)
		}
		w.Spec.Env = map[string]string{}
		for k, v := range o.WorkerEnv {
			w.Spec.Env[k] = v
		}
		if o.PerWorkerEnv != nil {
			for k, v := range o.PerWorkerEnv(i, w) {
				w.Spec.Env[k] = v
			}
		}
		c.Workers = append(c.Workers, w)
	}
	t.Cleanup(c.StopWorkers)
	if !o.DontStart {
		for _, w := range c.Workers {
			if err := w.Start(); err != nil {
				t.Fatal(err)
			}
		}
	}
	return c
}

// StopWorkers stops every worker (graceful, then kill).
func (c *Cluster) StopWorkers() {
	done := make(chan struct{}, len(c.Workers))
	for _, w := range c.Workers {
		go func(w *Worker) {
			w.Stop(20 * time.Second)
			done <- struct{}{}
		}(w)
	}
	for range c.Workers {
		<-done
	}
}

// Worker returns the worker with the given id.
func (c *Cluster) Worker(id string) *Worker {
	for _, w := range c.Workers {
		if w.Spec.ID == id {
			return w
		}
	}
	return nil
}

// WaitRegistered waits until every running worker is registered and has synced.
func (c *Cluster) WaitRegistered(ctx context.Context) error {
	_, err := c.Orch.WaitFor(ctx, func(st fakeorch.State) bool {
		for _, w := range c.Workers {
			if !w.Running() {
				continue
			}
			sw := st.Worker(w.Spec.ID)
			if sw == nil || sw.Syncs == 0 {
				return false
			}
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("workers did not register: %w\n%s", err, c.Diagnostics())
	}
	return nil
}

// WaitAllTerminal waits until every job is completed, failed or dead.
func (c *Cluster) WaitAllTerminal(ctx context.Context) (fakeorch.State, error) {
	return c.Orch.WaitFor(ctx, func(st fakeorch.State) bool { return len(st.Jobs) > 0 && st.AllTerminal() })
}

// JobSpec builds a job whose renditions go to processed/<id>/<res> and whose
// master playlist is processed/<id>/master.m3u8.
func JobSpec(id, source string, renditions []string, segmentTime int) protocol.Job {
	j := protocol.Job{
		JobID:       id,
		MovieID:     id,
		Input:       protocol.Input{SourceURL: source},
		OutputBase:  path.Join("processed", id),
		HLSSettings: protocol.HLSSettings{SegmentTime: segmentTime},
	}
	for _, r := range renditions {
		j.Outputs = append(j.Outputs, protocol.Output{
			Resolution: r, Bitrate: fakeorch.DefaultBitrates[r], Codec: "h264", DestPath: path.Join("processed", id, r),
		})
	}
	return j
}

// Clip is a generated source video in the NAS template.
type Clip struct {
	Rel      string // share-relative path, e.g. "movies/a.mkv"
	Height   int
	Audio    bool
	Seconds  float64
	Subtitle bool
}

// GenerateClips writes synthetic clips into dir/movies.
func GenerateClips(t testing.TB, dir string, opts ...testutil.ClipOptions) []Clip {
	t.Helper()
	movies := filepath.Join(dir, "movies")
	if err := os.MkdirAll(movies, 0o755); err != nil {
		t.Fatal(err)
	}
	var out []Clip
	for _, o := range opts {
		testutil.GenerateClip(t, movies, o)
		h := o.Height
		if h == 0 {
			h = 240
		}
		secs := o.Seconds
		if secs == 0 {
			secs = 2
		}
		out = append(out, Clip{Rel: "movies/" + o.Name, Height: h, Audio: o.Audio, Seconds: secs, Subtitle: o.Subtitles})
	}
	return out
}

// VerifyOutputs checks every completed job's HLS output (and, with probe,
// ffprobes the first segment of every rendition: codec h264 and height
// min(target, source)). heightOf maps a source to its height (0 = skip the
// height check).
func (c *Cluster) VerifyOutputs(st fakeorch.State, probe bool, heightOf func(source string) int) []string {
	var problems []string
	for _, j := range st.Jobs {
		if j.State != fakeorch.JobCompleted {
			continue
		}
		rep, err := fakeorch.VerifyJobOutput(c.NAS, &j.Spec, j.ManifestURL)
		if err != nil {
			problems = append(problems, fmt.Sprintf("job %s: %v", j.ID, err))
			continue
		}
		if !probe {
			continue
		}
		for _, o := range j.Spec.Outputs {
			dir := filepath.Join(c.NAS, filepath.FromSlash(o.DestPath))
			var first string
			for _, s := range rep.Segments {
				if filepath.Dir(s) == dir && !strings.HasSuffix(s, ".mp4") {
					first = s
					break
				}
			}
			if first == "" {
				problems = append(problems, fmt.Sprintf("job %s: no segment found for %s", j.ID, o.Resolution))
				continue
			}
			codec, height, err := ProbeVideo(first)
			if err != nil {
				problems = append(problems, fmt.Sprintf("job %s %s: ffprobe %s: %v", j.ID, o.Resolution, first, err))
				continue
			}
			if codec != "h264" {
				problems = append(problems, fmt.Sprintf("job %s %s: codec %s, want h264", j.ID, o.Resolution, codec))
			}
			if heightOf != nil {
				if src := heightOf(j.Spec.Input.SourceURL); src > 0 {
					want := min(src, ResolutionHeight(o.Resolution))
					if height != want {
						problems = append(problems, fmt.Sprintf("job %s %s: height %d, want %d (source %dp, never upscale)", j.ID, o.Resolution, height, want, src))
					}
				}
			}
		}
	}
	return problems
}

// ResolutionHeight maps "720p" to 720 ("source" and unknown to a large number).
func ResolutionHeight(r string) int {
	switch r {
	case "4k":
		return 2160
	case "source":
		return 1 << 20
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(r, "p")); err == nil {
		return n
	}
	return 1 << 20
}

// ProbeVideo returns the codec and height of the first video stream.
func ProbeVideo(file string) (codec string, height int, err error) {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,height", "-of", "json", file).Output()
	if err != nil {
		return "", 0, err
	}
	var res struct {
		Streams []struct {
			CodecName string `json:"codec_name"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", 0, fmt.Errorf("ffprobe output: %w", err)
	}
	if len(res.Streams) == 0 {
		return "", 0, fmt.Errorf("no video stream")
	}
	return res.Streams[0].CodecName, res.Streams[0].Height, nil
}

// HasAudio reports whether file has an audio stream.
func HasAudio(file string) bool {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a",
		"-show_entries", "stream=codec_name", "-of", "csv=p=0", file).Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// Diagnostics renders everything useful to debug a failed run: each job's
// history, orchestrator counters and violations, proxy stats, and the tail
// of every worker's log.
func (c *Cluster) Diagnostics() string {
	var b strings.Builder
	st := c.Orch.Snapshot()
	b.WriteString("\n======== DIAGNOSTICS ========\n")
	fmt.Fprintf(&b, "root: %s\norchestrator log: %s\n", c.Root, c.OrchLog)
	fmt.Fprintf(&b, "counters: %+v\n", st.Counters)
	if c.Proxy != nil {
		fmt.Fprintf(&b, "proxy: %s\n", c.Proxy.Stats())
	}
	for _, v := range st.Violations {
		fmt.Fprintf(&b, "VIOLATION %s %s %s %s: %s\n", v.At.Format("15:04:05.000"), v.Endpoint, v.WorkerID, v.JobID, v.Detail)
	}
	b.WriteString("---- workers (orchestrator view) ----\n")
	for _, w := range st.Workers {
		fmt.Fprintf(&b, "%s status=%s/%s current=%q last_seen=%s syncs=%d regs=%d done=%d failed=%d encoders=%v\n",
			w.ID, w.Status, w.StatusReason, w.CurrentJobID, w.LastSeen.Format("15:04:05.000"), w.Syncs, w.Registrations,
			w.JobsCompleted, w.JobsFailed, w.Info.Encoders)
	}
	b.WriteString("---- jobs ----\n")
	jobs := append([]fakeorch.Job(nil), st.Jobs...)
	sort.SliceStable(jobs, func(i, k int) bool { return !jobs[i].State.Terminal() && jobs[k].State.Terminal() })
	for _, j := range jobs {
		fmt.Fprintf(&b, "%s state=%s worker=%s attempts=%d failures=%d assignments=%d err=%q\n",
			j.ID, j.State, j.WorkerID, j.Attempts, j.Failures, j.Assignments, j.ErrorMsg)
		for _, e := range j.History {
			fmt.Fprintf(&b, "    %s %-18s %-10s #%d %s\n", e.At.Format("15:04:05.000"), e.Type, e.WorkerID, e.Attempt, oneLine(e.Detail, 160))
		}
	}
	for _, w := range c.Workers {
		fmt.Fprintf(&b, "---- %s log tail (%s; running=%v, starts=%d, exits=%+v) ----\n%s\n",
			w.Spec.ID, w.LogPath, w.Running(), w.Starts(), w.Exits(), w.LogTail(40))
	}
	b.WriteString("======== END DIAGNOSTICS ========\n")
	return b.String()
}

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " | ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
