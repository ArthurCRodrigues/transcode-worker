//go:build chaos

package chaos

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/test/chaosproxy"
	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
	"github.com/ArthurCRodrigues/transcode-worker/test/internal/harness"
)

// Experiment is one controlled fault-injection scenario.
type Experiment struct {
	Name       string
	Short      string // job id prefix
	Hypothesis string // what we expect to survive, in plain words
	UnixOnly   bool
	// FFmpegChaos points the workers at the chaosffmpeg shim.
	FFmpegChaos bool
	Injectors   []Injector
	// Setup runs after the steady state is established, before faults start.
	Setup func(r *Run)
	// Verify adds experiment-specific invariants (problems; empty = pass).
	Verify     func(r *Run, st fakeorch.State) []string
	VerifyName string
}

// Injector fires one kind of fault during the window.
type Injector struct {
	Name string
	// Interval is the random pause [min, max] before each Act; zero means
	// Act is called once, right when the window opens.
	Interval [2]time.Duration
	Begin    func(r *Run)                 // window opens (e.g. turn proxy faults on)
	Act      func(r *Run, rng *rand.Rand) // one fault
	End      func(r *Run)                 // window closes: undo everything
}

// Run is the state of one experiment run.
type Run struct {
	t     *testing.T
	Exp   *Experiment
	Seed  uint64
	C     *harness.Cluster
	Dir   string
	Clips []harness.Clip

	window      time.Duration
	windowStart time.Time
	stop        chan struct{} // closed when the fault window ends
	bg          sync.WaitGroup

	mu       sync.Mutex
	timeline []string
	counts   map[string]int
	expect   map[string][]fakeorch.JobState
	down     map[string]bool // deliberately stopped workers
	jobSeq   int
	problems []string // found by injectors while running (e.g. slow shutdowns)
	tags     map[string][]string
}

// Tag labels a job for experiment-specific checks.
func (r *Run) Tag(jobID, tag string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tags == nil {
		r.tags = map[string][]string{}
	}
	r.tags[tag] = append(r.tags[tag], jobID)
}

// Tagged returns the jobs labelled tag.
func (r *Run) Tagged(tag string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tags[tag])
}

// Logf adds an entry to the fault timeline.
func (r *Run) Logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	off := "setup"
	if !r.windowStart.IsZero() {
		off = fmt.Sprintf("t+%6.2fs", time.Since(r.windowStart).Seconds())
	}
	r.timeline = append(r.timeline, off+"  "+fmt.Sprintf(format, args...))
}

// Count increments a fault counter for the report.
func (r *Run) Count(key string, n int) {
	r.mu.Lock()
	r.counts[key] += n
	r.mu.Unlock()
}

// Problem records an invariant violation observed during the window.
func (r *Run) Problem(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.Logf("PROBLEM: %s", msg)
	r.mu.Lock()
	r.problems = append(r.problems, msg)
	r.mu.Unlock()
}

// Expect sets the acceptable terminal states of a job (default: completed).
func (r *Run) Expect(jobID string, states ...fakeorch.JobState) {
	r.mu.Lock()
	r.expect[jobID] = states
	r.mu.Unlock()
}

func (r *Run) expected(jobID string) []fakeorch.JobState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.expect[jobID]; ok {
		return e
	}
	return []fakeorch.JobState{fakeorch.JobCompleted}
}

// Enqueue submits a job (2 renditions, 1s segments) and returns its id.
func (r *Run) Enqueue(source string) string {
	r.mu.Lock()
	r.jobSeq++
	id := fmt.Sprintf("%s-%04d", r.Exp.Short, r.jobSeq)
	r.mu.Unlock()
	if _, err := r.C.Orch.Enqueue(harness.JobSpec(id, source, []string{"360p", "240p"}, 1)); err != nil {
		r.Problem("enqueue %s: %v", id, err)
	}
	return id
}

// Go runs f in the background; the recovery phase waits for it.
func (r *Run) Go(f func()) {
	r.bg.Add(1)
	go func() {
		defer r.bg.Done()
		f()
	}()
}

// Sleep waits d, or less if the window ends. It reports whether the window is still open.
func (r *Run) Sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.stop:
		return false
	}
}

// Open reports whether the fault window is still open.
func (r *Run) Open() bool {
	select {
	case <-r.stop:
		return false
	default:
		return true
	}
}

func uniform(rng *rand.Rand, lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(rng.Int64N(int64(hi-lo)))
}

func (r *Run) isDown(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.down[id]
}

func (r *Run) setDown(id string, down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if down {
		r.down[id] = true
	} else {
		delete(r.down, id)
	}
}

// Workers that are up (running and not deliberately stopped).
func (r *Run) upWorkers() []*harness.Worker {
	var out []*harness.Worker
	for _, w := range r.C.Workers {
		if w.Running() && !r.isDown(w.Spec.ID) {
			out = append(out, w)
		}
	}
	return out
}

// pickVictim prefers a worker that is transcoding (per the orchestrator),
// never takes down the last worker standing, and returns the job it holds.
//
// With probability preferBusy it wants a worker that holds a job, and waits up
// to 5s for one: test jobs last well under a second, so a single snapshot
// often finds everyone between jobs, and an experiment about crashing
// mid-job would then mostly crash idle workers. The rng is drawn the same
// number of times whatever happens, so seeds keep replaying.
func (r *Run) pickVictim(rng *rand.Rand, preferBusy float64) (*harness.Worker, *fakeorch.Job) {
	wantBusy := rng.Float64() < preferBusy
	pick := rng.Uint64()
	deadline := time.Now().Add(5 * time.Second)
	for {
		up := r.upWorkers()
		if len(up) <= 1 {
			return nil, nil
		}
		st := r.C.Orch.Snapshot()
		var busy []*harness.Worker
		for _, w := range up {
			if st.JobHeldBy(w.Spec.ID) != nil {
				busy = append(busy, w)
			}
		}
		cands := up
		if wantBusy {
			if len(busy) == 0 && r.Open() && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if len(busy) > 0 {
				cands = busy
			}
		}
		w := cands[pick%uint64(len(cands))]
		return w, st.JobHeldBy(w.Spec.ID)
	}
}

// restartLater restarts a stopped worker after d (or as soon as the window closes).
func (r *Run) restartLater(w *harness.Worker, d time.Duration) {
	r.Go(func() {
		r.Sleep(d)
		r.restart(w)
	})
}

func (r *Run) restart(w *harness.Worker) {
	if w.Running() {
		r.setDown(w.Spec.ID, false)
		return
	}
	if err := w.Start(); err != nil {
		r.Problem("restart %s: %v", w.Spec.ID, err)
		return
	}
	r.setDown(w.Spec.ID, false)
	r.Count("worker.restart", 1)
	r.Logf("restarted %s (same state dir)", w.Spec.ID)
}

// ffmpegProfile mirrors chaosffmpeg's Profile (its profile.json).
type ffmpegProfile struct {
	Crash      float64 `json:"crash"`
	Hang       float64 `json:"hang"`
	Exit       float64 `json:"exit"`
	MinDelayMS int     `json:"min_delay_ms,omitempty"`
	MaxDelayMS int     `json:"max_delay_ms,omitempty"`
}

func flagLookup(name string) string {
	if f := flag.Lookup(name); f != nil {
		return f.Value.String()
	}
	return ""
}

// setFFmpegProfile switches the chaosffmpeg shim's faults at runtime.
func (r *Run) setFFmpegProfile(p ffmpegProfile) {
	data, _ := json.Marshal(p)
	for _, w := range r.C.Workers {
		dir := filepath.Join(w.Spec.Dir, "chaosffmpeg")
		_ = os.MkdirAll(dir, 0o755)
		if err := os.WriteFile(filepath.Join(dir, "profile.json"), data, 0o644); err != nil {
			r.Problem("write ffmpeg profile: %v", err)
		}
	}
}

// ffmpegFaults counts injected ffmpeg faults from the shims' event logs.
func (r *Run) ffmpegFaults() map[string]int {
	out := map[string]int{}
	for _, w := range r.C.Workers {
		data, err := os.ReadFile(filepath.Join(w.Spec.Dir, "chaosffmpeg", "events.log"))
		if err != nil {
			continue
		}
		for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var e struct{ Fault string }
			if json.Unmarshal([]byte(l), &e) == nil && e.Fault != "" {
				out[e.Fault]++
			}
		}
	}
	return out
}

// windowFor shrinks the fault window when the go test -timeout cannot fit
// every remaining experiment (and says so).
func windowFor(t *testing.T, remaining int) time.Duration {
	want := *flagDuration
	deadline, ok := t.Deadline()
	if !ok || remaining <= 0 {
		return want
	}
	const overhead = 80 * time.Second // steady state + recovery + checks, typically
	budget := (time.Until(deadline)-30*time.Second)/time.Duration(remaining) - overhead
	if budget >= want {
		return want
	}
	w := max(budget, 10*time.Second)
	fmt.Printf("chaos: WARNING: -timeout too short for %d experiments of %s; shrinking this fault window to %s (pass -timeout 30m)\n",
		remaining, want, w.Round(time.Second))
	return w
}

// selected counts the experiments the -run filter will execute from index i on.
func selected(names []string, i int) int {
	pat := ""
	if f := flagLookup("test.run"); f != "" {
		parts := strings.SplitN(f, "/", 2)
		if len(parts) == 2 {
			pat = parts[1]
		}
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return len(names) - i
	}
	n := 0
	for _, name := range names[i:] {
		if re.MatchString(name) {
			n++
		}
	}
	return n
}

// runExperiment executes the steady state -> inject -> recover -> verify loop.
func runExperiment(t *testing.T, exp *Experiment, window time.Duration) {
	seed := deriveSeed(masterSeed, exp.Name)
	template, cs := sampleClips(t)
	dir := filepath.Join(runRoot, exp.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	r := &Run{t: t, Exp: exp, Seed: seed, Dir: dir, Clips: cs, window: window,
		stop: make(chan struct{}), counts: map[string]int{}, expect: map[string][]fakeorch.JobState{}, down: map[string]bool{}}
	r.C = harness.StartCluster(t, harness.ClusterOptions{
		Workers:      *flagWorkers,
		WorkerBinary: workerBin,
		Root:         dir,
		NASTemplate:  template,
		IDPrefix:     "w",
		Orch: fakeorch.Options{
			LeaseTimeout:  5 * time.Second, // 5 missed heartbeats
			MaxAttempts:   25,              // chaos makes valid jobs fail often; dead = bug
			StrictHeaders: true,
			Seed:          seed,
		},
		Proxy:     &chaosproxy.Options{Seed: seed},
		WorkerEnv: map[string]string{"WORKER_STALL_TIMEOUT": "3s"},
		PerWorkerEnv: func(i int, w *harness.Worker) map[string]string {
			if !exp.FFmpegChaos {
				return nil
			}
			return map[string]string{
				"WORKER_FFMPEG_PATH": shimBin,
				"CHAOS_REAL_FFMPEG":  realFFmpeg,
				"CHAOS_FFMPEG_SEED":  fmt.Sprint(deriveSeed(seed, w.Spec.ID)),
				"CHAOS_FFMPEG_STATE": filepath.Join(w.Spec.Dir, "chaosffmpeg"),
				"CHAOS_FFMPEG_STRIP": runRoot,
			}
		},
	})
	if exp.FFmpegChaos {
		r.setFFmpegProfile(ffmpegProfile{}) // off until the window opens
	}

	// RSS sampling for the whole run.
	sampleCtx, stopSampling := context.WithCancel(context.Background())
	defer stopSampling()
	go func() {
		tk := time.NewTicker(500 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-sampleCtx.Done():
				return
			case <-tk.C:
				for _, w := range r.C.Workers {
					_, _ = w.SampleRSS()
				}
			}
		}
	}()

	var rep *Report
	defer func() {
		if rep == nil {
			rep = &Report{Exp: exp, Seed: seed, Window: window, Aborted: true}
		}
		r.finish(rep)
	}()

	// ---- 1. steady state: prove the system works without faults ----
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := r.C.WaitRegistered(ctx); err != nil {
		t.Fatalf("steady state: %v", err)
	}
	for i := 0; i < len(r.C.Workers); i++ {
		r.Enqueue(cs[i%len(cs)].Rel)
	}
	if st, err := r.C.WaitAllTerminal(ctx); err != nil || st.CountByState()[fakeorch.JobCompleted] != len(st.Jobs) {
		t.Fatalf("steady state not established WITHOUT faults (the worker is broken, not just unresilient): %v%s", err, r.C.Diagnostics())
	}
	r.Logf("steady state established: %d baseline jobs completed", len(r.C.Workers))
	if exp.Setup != nil {
		exp.Setup(r)
	}

	// ---- 2. inject faults under load ----
	r.mu.Lock()
	r.windowStart = time.Now()
	r.mu.Unlock()
	r.Logf("fault window opens (%s)", window)
	var inj sync.WaitGroup
	for i := range exp.Injectors {
		in := &exp.Injectors[i]
		if in.Begin != nil {
			in.Begin(r)
		}
		if in.Act == nil {
			continue
		}
		rng := rand.New(rand.NewPCG(seed, deriveSeed(seed, in.Name)))
		inj.Add(1)
		go func() {
			defer inj.Done()
			if in.Interval[1] == 0 {
				in.Act(r, rng)
				return
			}
			for r.Sleep(uniform(rng, in.Interval[0], in.Interval[1])) {
				in.Act(r, rng)
			}
		}()
	}
	inj.Add(1)
	go func() {
		defer inj.Done()
		r.loadGenerator(rand.New(rand.NewPCG(seed, deriveSeed(seed, "load"))))
	}()
	time.Sleep(window)
	close(r.stop)
	inj.Wait()

	// ---- 3. recover: everything off, everyone back ----
	for i := range exp.Injectors {
		if end := exp.Injectors[i].End; end != nil {
			end(r)
		}
	}
	r.healAll()
	r.bg.Wait() // pending restarts and shutdown checks
	for _, w := range r.C.Workers {
		if !w.Running() && r.isDown(w.Spec.ID) {
			r.restart(w)
		}
	}
	r.Logf("fault window closed; all faults off, killed workers restarted")
	recStart := time.Now()
	rctx, rcancel := context.WithTimeout(context.Background(), *flagRecovery)
	defer rcancel()
	_, liveErr := r.C.WaitAllTerminal(rctx)
	recovery := time.Since(recStart)
	r.Logf("recovery: all jobs terminal=%v after %s", liveErr == nil, recovery.Round(10*time.Millisecond))

	// ---- 4. quiesce: let workers flush outboxes and clean up ----
	qctx, qcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer qcancel()
	quietSince := time.Now()
	_, qerr := r.C.Orch.WaitFor(qctx, func(st fakeorch.State) bool {
		for _, w := range r.C.Workers {
			sw := st.Worker(w.Spec.ID)
			if !w.Running() {
				continue
			}
			if sw == nil || sw.LastSeen.Before(quietSince) || sw.Status != "IDLE" || sw.CurrentJobID != "" {
				return false
			}
		}
		return true
	})
	if qerr != nil {
		r.Logf("workers did not all report IDLE within 30s after recovery")
	}
	time.Sleep(1500 * time.Millisecond) // scratch cleanup runs right after the result is queued
	st := r.C.Orch.Snapshot()

	// ---- 5. verify the steady-state hypothesis ----
	rep = &Report{Exp: exp, Seed: seed, Window: window, Recovery: recovery, Recovered: liveErr == nil}
	rep.Checks = r.invariants(st, liveErr)
	if exp.Verify != nil {
		name := exp.VerifyName
		if name == "" {
			name = "experiment-specific"
		}
		rep.Checks = append(rep.Checks, check(name, exp.Verify(r, st)))
	}
	r.mu.Lock()
	extra := slices.Clone(r.problems)
	r.mu.Unlock()
	rep.Checks = append(rep.Checks, check("observed during the window", extra))
	rep.fill(r, st)
}

// loadGenerator keeps every worker busy: it tops the queue up to 2 jobs per
// worker, cycling through the sample clips.
func (r *Run) loadGenerator(rng *rand.Rand) {
	tk := time.NewTicker(250 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-tk.C:
		}
		// Keep 2 jobs per worker queued, so workers go straight from one job
		// to the next and faults find them busy.
		st := r.C.Orch.Snapshot()
		total := len(st.Jobs)
		for q := st.CountByState()[fakeorch.JobQueued]; q < 2*len(r.C.Workers) && total < 600; q++ {
			r.Enqueue(r.Clips[rng.IntN(len(r.Clips))].Rel)
			total++
		}
	}
}

// healAll turns off every fault source.
func (r *Run) healAll() {
	_ = r.C.Proxy.SetFaults(chaosproxy.Faults{})
	r.C.Proxy.Heal()
	r.C.Orch.ClearFaults()
	if r.Exp.FFmpegChaos {
		r.setFFmpegProfile(ffmpegProfile{})
	}
}

// finish prints the report and saves artifacts.
func (r *Run) finish(rep *Report) {
	text := rep.String()
	fmt.Print(text)
	failed := r.t.Failed() || !rep.Pass()
	if !rep.Pass() {
		for _, c := range rep.Checks {
			if !c.OK {
				r.t.Errorf("invariant violated: %s:\n  - %s", c.Name, strings.Join(c.Details, "\n  - "))
			}
		}
	}
	r.mu.Lock()
	timeline := strings.Join(r.timeline, "\n")
	r.mu.Unlock()
	if failed {
		r.t.Logf("fault timeline:\n%s", timeline)
		r.t.Log(r.C.Diagnostics())
	}
	_ = os.WriteFile(filepath.Join(r.Dir, "report.txt"), []byte(text), 0o644)
	_ = os.WriteFile(filepath.Join(r.Dir, "timeline.txt"), []byte(timeline+"\n"), 0o644)
	if b, err := json.MarshalIndent(r.C.Orch.Snapshot(), "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(r.Dir, "orchestrator-state.json"), b, 0o644)
	}
	_ = os.WriteFile(filepath.Join(r.Dir, "diagnostics.txt"), []byte(r.C.Diagnostics()), 0o644)
	if *flagReport != "" {
		if f, err := os.OpenFile(*flagReport, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(text)
			f.Close()
		}
	}
	if *flagArtifacts != "" {
		saveArtifacts(r, filepath.Join(*flagArtifacts, r.Exp.Name))
	}
	if !failed && *flagArtifacts == "" {
		r.t.Cleanup(func() { _ = os.RemoveAll(r.Dir) }) // after the cluster stopped
	}
}

// saveArtifacts copies logs, state and reports (not the media) to dst.
func saveArtifacts(r *Run, dst string) {
	_ = os.MkdirAll(dst, 0o755)
	for _, f := range []string{"report.txt", "timeline.txt", "orchestrator-state.json", "diagnostics.txt", "orchestrator.log"} {
		_ = harness.CopyFile(filepath.Join(r.Dir, f), filepath.Join(dst, f))
	}
	for _, w := range r.C.Workers {
		_ = harness.CopyFile(w.LogPath, filepath.Join(dst, w.Spec.ID+".log"))
		_ = harness.CopyFile(filepath.Join(w.Spec.Dir, "chaosffmpeg", "events.log"), filepath.Join(dst, w.Spec.ID+"-ffmpeg-events.log"))
	}
}
