//go:build chaos

package chaos

import (
	"fmt"
	"strings"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
)

// Report summarises one experiment for humans.
type Report struct {
	Exp       *Experiment
	Seed      uint64
	Window    time.Duration
	Recovery  time.Duration
	Recovered bool
	Aborted   bool
	Checks    []Check

	lines []string // fault and job statistics
}

// Pass reports whether every invariant held.
func (rep *Report) Pass() bool {
	if rep.Aborted {
		return false
	}
	for _, c := range rep.Checks {
		if !c.OK {
			return false
		}
	}
	return true
}

func (rep *Report) add(label, format string, args ...any) {
	rep.lines = append(rep.lines, fmt.Sprintf("  %-13s%s", label, fmt.Sprintf(format, args...)))
}

// fill gathers the statistics from the run.
func (rep *Report) fill(r *Run, st fakeorch.State) {
	r.mu.Lock()
	counts := map[string]int{}
	for k, v := range r.counts {
		counts[k] = v
	}
	r.mu.Unlock()

	ps := r.C.Proxy.Stats()
	if ps.Injected() > 0 || ps.Latency > 0 {
		rep.add("network", "%s", ps)
	}
	oc := st.Counters
	var orch []string
	if oc.Restarts > 0 {
		orch = append(orch, fmt.Sprintf("restarts=%d (losing assignments: %d)", oc.Restarts, oc.RestartsLosing))
	}
	if len(oc.Faults) > 0 {
		var f []string
		for _, k := range sortedKeys(oc.Faults) {
			f = append(f, fmt.Sprintf("%s=%d", k, oc.Faults[k]))
		}
		orch = append(orch, "injected: "+strings.Join(f, " "))
	}
	if len(orch) > 0 {
		rep.add("orchestrator", "%s", strings.Join(orch, " · "))
	}
	var local []string
	for _, k := range sortedKeys(counts) {
		local = append(local, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	if len(local) > 0 {
		rep.add("host faults", "%s", strings.Join(local, " "))
	}
	if r.Exp.FFmpegChaos {
		ff := r.ffmpegFaults()
		rep.add("ffmpeg", "crash=%d hang=%d exit=%d (injected by chaosffmpeg)", ff["crash"], ff["hang"], ff["exit"])
	}

	byState := st.CountByState()
	assign, attempts, maxAssign := 0, 0, 0
	maxJob := ""
	for _, j := range st.Jobs {
		assign += j.Assignments
		attempts += j.Attempts
		if j.Assignments > maxAssign {
			maxAssign, maxJob = j.Assignments, j.ID
		}
	}
	n := max(len(st.Jobs), 1)
	rep.add("jobs", "%d total: %d completed, %d failed, %d dead, %d unfinished · %d assignments (%.2f/job), %d started, max %d (%s)",
		len(st.Jobs), byState[fakeorch.JobCompleted], byState[fakeorch.JobFailed], byState[fakeorch.JobDead],
		byState[fakeorch.JobQueued]+byState[fakeorch.JobAssigned], assign, float64(assign)/float64(n), attempts, maxAssign, maxJob)
	var rq []string
	for _, k := range sortedKeys(oc.Requeues) {
		rq = append(rq, fmt.Sprintf("%s=%d", k, oc.Requeues[k]))
	}
	if len(rq) == 0 {
		rq = []string{"none"}
	}
	rep.add("requeues", "%s", strings.Join(rq, " "))
	rep.add("results", "completed=%d failed=%d duplicates=%d stale=%d · stale progress=%d · cancels sent=%d · re-registrations=%d",
		oc.Completed, oc.FailedResults, oc.DuplicateFinalizes, oc.StaleFinalizes, oc.StaleProgress, oc.CancelsSent, oc.NotRegistered)
}

func (rep *Report) String() string {
	var b strings.Builder
	e := rep.Exp
	fmt.Fprintf(&b, "\n──────── chaos experiment: %s ────────\n", e.Name)
	fmt.Fprintf(&b, "  %-13s%s\n", "hypothesis", e.Hypothesis)
	fmt.Fprintf(&b, "  %-13sexperiment %d (master %d) · fault window %s · %d workers\n", "seed", rep.Seed, masterSeed, rep.Window, *flagWorkers)
	for _, l := range rep.lines {
		b.WriteString(l + "\n")
	}
	if rep.Aborted {
		fmt.Fprintf(&b, "  %-13sABORTED before the invariants could be checked (see the test log)\n", "verdict")
	} else {
		state := "all jobs terminal"
		if !rep.Recovered {
			state = "NOT all jobs terminal"
		}
		fmt.Fprintf(&b, "  %-13s%s %s after faults stopped (deadline %s)\n", "recovery", state, rep.Recovery.Round(10*time.Millisecond), *flagRecovery)
		b.WriteString("  invariants\n")
		for _, c := range rep.Checks {
			mark := "PASS"
			if !c.OK {
				mark = "FAIL"
			}
			fmt.Fprintf(&b, "    %s  %s", mark, c.Name)
			if c.Summary != "" {
				fmt.Fprintf(&b, " — %s", c.Summary)
			}
			b.WriteString("\n")
			for _, d := range c.Details {
				fmt.Fprintf(&b, "          - %s\n", d)
			}
		}
		verdict := "steady-state hypothesis HOLDS"
		if !rep.Pass() {
			verdict = "steady-state hypothesis VIOLATED"
		}
		fmt.Fprintf(&b, "  %-13s%s\n", "verdict", verdict)
	}
	fmt.Fprintf(&b, "  %-13sgo test -tags chaos -v ./test/chaos/ -run 'TestChaos/%s$' -args -chaos.seed=%d -chaos.duration=%s\n",
		"reproduce", e.Name, masterSeed, rep.Window)
	return b.String()
}
