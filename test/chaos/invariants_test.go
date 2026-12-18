//go:build chaos

package chaos

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
	"github.com/ArthurCRodrigues/transcode-worker/test/internal/harness"
)

// Check is the verdict on one invariant.
type Check struct {
	Name    string
	OK      bool
	Summary string   // one line, shown for passing checks too
	Details []string // offenders
}

func check(name string, problems []string) Check {
	return Check{Name: name, OK: len(problems) == 0, Details: capList(problems, 25)}
}

func capList(l []string, n int) []string {
	if len(l) <= n {
		return l
	}
	return append(slices.Clone(l[:n]), fmt.Sprintf("... and %d more", len(l)-n))
}

// invariants evaluates the steady-state hypothesis shared by every experiment.
func (r *Run) invariants(st fakeorch.State, liveErr error) []Check {
	var checks []Check
	jobIDs := make([]string, 0, len(st.Jobs))
	for _, j := range st.Jobs {
		jobIDs = append(jobIDs, j.ID)
	}

	// 1. Liveness: everything terminal in time, and terminal as expected.
	var live []string
	if liveErr != nil {
		live = append(live, fmt.Sprintf("not every job finished within %s of the faults stopping", *flagRecovery))
	}
	completed, failedOK := 0, 0
	for _, j := range st.Jobs {
		want := r.expected(j.ID)
		switch {
		case !j.State.Terminal():
			live = append(live, fmt.Sprintf("%s still %s (holder %q) after %d assignments; last events: %s", j.ID, j.State, j.WorkerID, j.Assignments, lastEvents(j, 4)))
		case !slices.Contains(want, j.State):
			live = append(live, fmt.Sprintf("%s ended %s, expected %v: %s; last events: %s", j.ID, j.State, want, j.ErrorMsg, lastEvents(j, 4)))
		case j.State == fakeorch.JobCompleted:
			completed++
		default:
			failedOK++
		}
	}
	c := check("liveness: every job terminal, as expected", live)
	c.Summary = fmt.Sprintf("%d/%d jobs completed, %d failed as expected", completed, len(st.Jobs), failedOK)
	checks = append(checks, c)

	// 2. Output integrity.
	probs := r.C.VerifyOutputs(st, true, r.heightOf)
	c = check("integrity: complete playlists, non-empty segments, right codec and height", probs)
	c.Summary = fmt.Sprintf("%d completed outputs verified (ffprobe on every rendition)", completed)
	checks = append(checks, c)

	// 3. No visible partial output.
	left, err := fakeorch.FindLeftovers(r.C.NAS)
	if err != nil {
		left = append(left, "scan failed: "+err.Error())
	}
	checks = append(checks, check("no partial output on the NAS (*.staging-*, *.old-*, .*.tmp-*)", left))

	// 4. No orphan ffmpeg processes.
	var markers []string
	var workerPIDs []int
	for _, w := range r.C.Workers {
		markers = append(markers, w.TempDir)
		if pid := w.PID(); pid > 0 {
			workerPIDs = append(workerPIDs, pid)
		}
	}
	orphans, err := harness.FindProcesses(markers, workerPIDs...)
	var op []string
	if err != nil {
		op = append(op, "process scan failed: "+err.Error())
	}
	for _, o := range orphans {
		op = append(op, fmt.Sprintf("pid %d: %s", o.PID, oneLine(o.Cmdline, 200)))
	}
	checks = append(checks, check("no orphan ffmpeg processes", op))
	harness.KillProcesses(orphans) // do not leak them past the test

	// 5. Clean local state: no scratch dirs, empty outboxes.
	var stateProbs []string
	for _, w := range r.C.Workers {
		sl, _ := harness.ScratchLeftovers(w.TempDir, jobIDs)
		for _, s := range sl {
			stateProbs = append(stateProbs, fmt.Sprintf("%s: scratch dir left: %s", w.Spec.ID, s))
		}
		ob, _ := harness.OutboxEntries(w.StateDir)
		for _, o := range ob {
			stateProbs = append(stateProbs, fmt.Sprintf("%s: undelivered result: %s", w.Spec.ID, o))
		}
	}
	checks = append(checks, check("clean worker state: no scratch dirs, empty outboxes", stateProbs))

	// 6. Protocol.
	var vs []string
	for _, v := range st.Violations {
		vs = append(vs, fmt.Sprintf("%s %s worker=%s job=%s: %s", v.At.Format("15:04:05.000"), v.Endpoint, v.WorkerID, v.JobID, v.Detail))
	}
	checks = append(checks, check("protocol: no violations recorded by the orchestrator", vs))

	// 7. Worker health: alive, no surprise exits, memory bounded, clean logs.
	limitMB := *flagRSSLimit
	if *flagRace {
		limitMB *= 10
	}
	var health []string
	var rss []string
	for _, w := range r.C.Workers {
		if !w.Running() {
			health = append(health, fmt.Sprintf("%s is not running at the end", w.Spec.ID))
		}
		for _, e := range w.UnexpectedExits() {
			health = append(health, fmt.Sprintf("%s exited on its own (code %d, after %s): %s", w.Spec.ID, e.Code, e.Uptime.Round(100e6), e.Err))
		}
		mb := float64(w.MaxRSS()) / (1 << 20)
		rss = append(rss, fmt.Sprintf("%s %.1fMB", w.Spec.ID, mb))
		if mb > float64(limitMB) {
			health = append(health, fmt.Sprintf("%s peak RSS %.1fMB exceeds %dMB", w.Spec.ID, mb, limitMB))
		}
		for _, l := range w.ScanLog("panic:", "fatal error:", "WARNING: DATA RACE") {
			health = append(health, fmt.Sprintf("%s log: %s", w.Spec.ID, oneLine(l, 200)))
		}
	}
	c = check("worker health: alive, no crashes/panics/races, RSS bounded", health)
	c.Summary = "peak RSS " + strings.Join(rss, ", ") + fmt.Sprintf(" (limit %dMB)", limitMB)
	checks = append(checks, c)
	return checks
}

func (r *Run) heightOf(src string) int {
	for _, c := range r.Clips {
		if c.Rel == src {
			return c.Height
		}
	}
	return 0
}

func lastEvents(j fakeorch.Job, n int) string {
	h := j.History
	if len(h) > n {
		h = h[len(h)-n:]
	}
	parts := make([]string, 0, len(h))
	for _, e := range h {
		s := string(e.Type)
		if e.WorkerID != "" {
			s += "@" + e.WorkerID
		}
		if e.Detail != "" {
			s += "(" + oneLine(e.Detail, 60) + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " → ")
}

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " | ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// handedBack reports whether, after `since`, worker w delivered a result for
// job (accepted or not) — i.e. it did not leave the orchestrator to wait for
// the lease — and whether that attempt's lease expired anyway.
func handedBack(j *fakeorch.Job, w string, attempt int, since int64) (delivered, leaseExpired bool) {
	for _, e := range j.History {
		if e.At.UnixNano() < since {
			continue
		}
		switch e.Type {
		case fakeorch.EvFailed, fakeorch.EvCompleted, fakeorch.EvStaleFinalize, fakeorch.EvDuplicateFinalize:
			if e.WorkerID == w {
				delivered = true
			}
		case fakeorch.EvRequeued, fakeorch.EvDead:
			if e.Attempt == attempt && strings.HasPrefix(e.Detail, fakeorch.ReasonLeaseExpired) {
				leaseExpired = true
			}
		}
	}
	return delivered, leaseExpired
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
