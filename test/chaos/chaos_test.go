//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/test/chaosproxy"
	"github.com/ArthurCRodrigues/transcode-worker/test/fakeorch"
	"github.com/ArthurCRodrigues/transcode-worker/test/internal/harness"
)

// TestChaos runs every experiment in sequence (a fresh cluster each).
func TestChaos(t *testing.T) {
	exps := experiments()
	names := make([]string, len(exps))
	for i, e := range exps {
		names[i] = e.Name
	}
	for i, e := range exps {
		t.Run(e.Name, func(t *testing.T) {
			if e.UnixOnly && runtime.GOOS == "windows" {
				t.Skipf("%s needs Unix signals and permissions", e.Name)
			}
			runExperiment(t, e, windowFor(t, selected(names, i)))
		})
	}
}

const sec = time.Second

func experiments() []*Experiment {
	return []*Experiment{
		{
			Name: "NetworkChaos", Short: "net",
			Hypothesis: "a flaky LAN (latency, 502/503, resets, blackholes, lost and corrupted responses, partitions longer than the lease) delays work but never loses or corrupts it",
			Injectors: []Injector{
				networkFaults(1),
				partitions([2]time.Duration{8 * sec, 16 * sec}, [2]time.Duration{1 * sec, 8 * sec}),
			},
		},
		{
			Name: "OrchestratorRestarts", Short: "orch",
			Hypothesis: "the orchestrator restarting (forgetting every registration, sometimes every assignment) makes workers re-register and carry on; no job is lost or stuck",
			Injectors:  []Injector{orchestratorRestarts([2]time.Duration{6 * sec, 12 * sec}, 0.4)},
		},
		{
			Name: "LostResponses", Short: "lost",
			Hypothesis: "when the orchestrator commits an assignment or a result and the answer is lost, reconciliation requeues the assignment and result retries are idempotent",
			Injectors:  []Injector{lostResponses()},
		},
		{
			Name: "WorkerCrashes", Short: "crash",
			Hypothesis: "a PC losing power mid-job (SIGKILL) and booting later loses nothing: the job is handed back, the orphaned ffmpeg dies, scratch and staging leftovers are cleaned on restart",
			Injectors:  []Injector{workerCrashes([2]time.Duration{3 * sec, 8 * sec}, [2]time.Duration{500 * time.Millisecond, 6 * sec})},
			Verify:     requireHits("worker.sigkill.mid_job", "power cut"),
			VerifyName: "conclusive: power cuts hit workers in the middle of a job",
		},
		{
			Name: "GracefulShutdown", Short: "term", UnixOnly: true,
			Hypothesis: "shutting a PC down (SIGTERM) mid-job exits within 15s with code 0 and hands the job back at once (FAILED, retryable) instead of making the orchestrator wait for the lease",
			Injectors:  []Injector{gracefulShutdowns([2]time.Duration{5 * sec, 10 * sec})},
			Verify:     requireHits("worker.sigterm.mid_job", "SIGTERM"),
			VerifyName: "conclusive: shutdowns hit workers in the middle of a job",
		},
		{
			Name: "FFmpegChaos", Short: "ff", FFmpegChaos: true,
			Hypothesis: "ffmpeg crashing, hanging (and ignoring SIGTERM) or failing outright is contained: hung encoders are killed by the stall watchdog, failures are retried, nothing half-done is published",
			Injectors:  []Injector{ffmpegFaults(ffmpegProfile{Crash: 0.15, Hang: 0.08, Exit: 0.12, MinDelayMS: 50, MaxDelayMS: 800})},
		},
		{
			Name: "NASFaults", Short: "nas", UnixOnly: true,
			Hypothesis: "a NAS share that turns read-only for a while delays publishing without corrupting it; a missing or vanished input fails its job once (non-retryable) instead of looping",
			Setup:      poisonJobs,
			Injectors: []Injector{
				readOnlyNAS([2]time.Duration{8 * sec, 16 * sec}, [2]time.Duration{2 * sec, 6 * sec}),
				vanishingInputs([2]time.Duration{6 * sec, 14 * sec}),
			},
			Verify:     verifyBrokenJobsFailFast,
			VerifyName: "broken jobs fail fast: non-retryable, never retried in a loop",
		},
		{
			Name: "Storm", Short: "storm", FFmpegChaos: true,
			Hypothesis: "everything at once at lower rates (network faults, partitions, orchestrator restarts, power cuts, ffmpeg faults): the system still converges",
			Injectors: []Injector{
				networkFaults(0.5),
				partitions([2]time.Duration{15 * sec, 30 * sec}, [2]time.Duration{1 * sec, 6 * sec}),
				orchestratorRestarts([2]time.Duration{12 * sec, 25 * sec}, 0.3),
				workerCrashes([2]time.Duration{6 * sec, 15 * sec}, [2]time.Duration{500 * time.Millisecond, 5 * sec}),
				ffmpegFaults(ffmpegProfile{Crash: 0.07, Hang: 0.04, Exit: 0.06, MinDelayMS: 50, MaxDelayMS: 800}),
			},
		},
	}
}

// ===== injectors =====

// networkFaults turns on per-request proxy faults for the whole window.
func networkFaults(scale float64) Injector {
	f := chaosproxy.Faults{
		LatencyProb: 0.3, LatencyBase: 20 * time.Millisecond, LatencyJitter: 200 * time.Millisecond,
		ErrorProb: 0.05, ResetProb: 0.04, BlackholeProb: 0.02, BlackholeMax: 6 * sec,
		DropResponseProb: 0.05, CorruptProb: 0.04,
	}.Scale(scale)
	return Injector{
		Name: "network",
		Begin: func(r *Run) {
			if err := r.C.Proxy.SetFaults(f); err != nil {
				r.Problem("proxy faults: %v", err)
			}
			r.Logf("proxy faults on: latency %.0f%% (%s+%s), 502/503 %.0f%%, reset %.0f%%, blackhole %.0f%%, lost response %.0f%%, corrupt body %.0f%%",
				f.LatencyProb*100, f.LatencyBase, f.LatencyJitter, f.ErrorProb*100, f.ResetProb*100, f.BlackholeProb*100, f.DropResponseProb*100, f.CorruptProb*100)
		},
		End: func(r *Run) { _ = r.C.Proxy.SetFaults(chaosproxy.Faults{}) },
	}
}

// partitions cut the LAN for a random length every so often (some longer
// than the 5s lease, so jobs get requeued while their worker keeps going).
func partitions(every, length [2]time.Duration) Injector {
	return Injector{
		Name: "partition", Interval: every,
		Act: func(r *Run, rng *rand.Rand) {
			d := uniform(rng, length[0], length[1])
			r.C.Proxy.Partition(d)
			r.Logf("network partition for %s", d.Round(10*time.Millisecond))
		},
		End: func(r *Run) { r.C.Proxy.Heal() },
	}
}

func orchestratorRestarts(every [2]time.Duration, loseProb float64) Injector {
	return Injector{
		Name: "orchestrator-restart", Interval: every,
		Act: func(r *Run, rng *rand.Rand) {
			if rng.Float64() < loseProb {
				r.C.Orch.RestartAndLoseAssignments()
				r.Logf("orchestrator restart (registrations AND assignments lost)")
			} else {
				r.C.Orch.Restart()
				r.Logf("orchestrator restart (registrations lost, job table kept)")
			}
		},
	}
}

// lostResponses makes the orchestrator process requests and then lose the answer.
func lostResponses() Injector {
	faults := map[fakeorch.Endpoint]fakeorch.Fault{
		fakeorch.EndpointSync:     {DropResponseRate: 0.25, ErrorRate: 0.03},
		fakeorch.EndpointRegister: {DropResponseRate: 0.2},
		fakeorch.EndpointProgress: {DropResponseRate: 0.2},
		fakeorch.EndpointFinalize: {DropResponseRate: 0.3, ErrorRate: 0.03},
	}
	return Injector{
		Name: "lost-responses",
		Begin: func(r *Run) {
			if err := r.C.Orch.SetFaults(faults); err != nil {
				r.Problem("orchestrator faults: %v", err)
			}
			r.Logf("orchestrator commits then drops: sync 25%%, register 20%%, progress 20%%, finalize 30%% (+3%% plain errors)")
		},
		End: func(r *Run) { r.C.Orch.ClearFaults() },
	}
}

// workerCrashes pulls the plug on a (preferably busy) worker and plugs it
// back in later with the same state dir.
func workerCrashes(every, downFor [2]time.Duration) Injector {
	return Injector{
		Name: "power-cut", Interval: every,
		Act: func(r *Run, rng *rand.Rand) {
			w, j := r.pickVictim(rng, 0.8)
			if w == nil {
				return
			}
			r.setDown(w.Spec.ID, true)
			if err := w.Kill(); err != nil {
				r.setDown(w.Spec.ID, false)
				return
			}
			r.Count("worker.sigkill", 1)
			held := "idle"
			if j != nil {
				r.Count("worker.sigkill.mid_job", 1)
				held = fmt.Sprintf("holding %s at %.0f%%", j.ID, j.Progress)
			}
			d := uniform(rng, downFor[0], downFor[1])
			r.Logf("SIGKILL %s (%s); powered back on in %s", w.Spec.ID, held, d.Round(10*time.Millisecond))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = w.Wait(ctx)
			cancel()
			r.restartLater(w, d)
		},
	}
}

// gracefulShutdowns SIGTERMs a busy worker and checks the shutdown contract.
func gracefulShutdowns(every [2]time.Duration) Injector {
	return Injector{
		Name: "sigterm", Interval: every,
		Act: func(r *Run, rng *rand.Rand) {
			if !harness.CanTerminate {
				return
			}
			since := time.Now().UnixNano()
			w, j := r.pickVictim(rng, 0.9)
			if w == nil {
				return
			}
			id := w.Spec.ID
			var jobID string
			attempt := 0
			if j != nil {
				jobID, attempt = j.ID, j.Assignments
			}
			r.setDown(id, true)
			sent := time.Now()
			if err := w.Terminate(); err != nil {
				r.setDown(id, false)
				return
			}
			r.Count("worker.sigterm", 1)
			if jobID != "" {
				r.Count("worker.sigterm.mid_job", 1)
			}
			r.Logf("SIGTERM %s (holding %q)", id, jobID)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			e, err := w.Wait(ctx)
			cancel()
			took := time.Since(sent)
			switch {
			case err != nil:
				r.Problem("%s still running 20s after SIGTERM (limit 15s)", id)
				_ = w.Kill()
				kctx, kcancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, _ = w.Wait(kctx)
				kcancel()
			case took > 15*time.Second:
				r.Problem("%s took %s to exit after SIGTERM (limit 15s)", id, took.Round(10*time.Millisecond))
			case e.Code != 0:
				r.Problem("%s exited with code %d after SIGTERM, want 0", id, e.Code)
			default:
				r.Logf("%s exited cleanly in %s", id, took.Round(10*time.Millisecond))
			}
			if jobID != "" {
				var delivered, expired bool
				deadline := time.Now().Add(2 * time.Second)
				for {
					st := r.C.Orch.Snapshot()
					if jj := st.Job(jobID); jj != nil {
						delivered, expired = handedBack(jj, id, attempt, since)
					}
					if delivered || time.Now().After(deadline) {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				switch {
				case !delivered:
					r.Problem("%s held %s when told to shut down but did not report it back before exiting (the orchestrator must wait for the lease)", id, jobID)
				case expired:
					r.Problem("the lease of %s (attempt %d) expired although %s shut down gracefully", jobID, attempt, id)
				default:
					r.Count("sigterm.handed_back", 1)
				}
			}
			r.restartLater(w, uniform(rng, 500*time.Millisecond, 3*sec))
		},
	}
}

func ffmpegFaults(p ffmpegProfile) Injector {
	return Injector{
		Name: "ffmpeg",
		Begin: func(r *Run) {
			r.setFFmpegProfile(p)
			r.Logf("ffmpeg faults on: crash %.0f%%, hang %.0f%%, immediate failure %.0f%% (stall timeout 3s)", p.Crash*100, p.Hang*100, p.Exit*100)
		},
		End: func(r *Run) { r.setFFmpegProfile(ffmpegProfile{}) },
	}
}

// readOnlyNAS makes processed/ read-only for a while (a NAS remounting
// read-only after an error, or a permissions hiccup on the share).
func readOnlyNAS(every, length [2]time.Duration) Injector {
	processed := func(r *Run) string { return filepath.Join(r.C.NAS, "processed") }
	return Injector{
		Name: "nas-readonly", Interval: every,
		Begin: func(r *Run) {
			if os.Geteuid() == 0 {
				r.Logf("running as root: chmod cannot make the share read-only, read-only NAS fault skipped")
			}
		},
		Act: func(r *Run, rng *rand.Rand) {
			if os.Geteuid() == 0 {
				return
			}
			d := uniform(rng, length[0], length[1])
			if err := os.Chmod(processed(r), 0o555); err != nil {
				r.Problem("chmod: %v", err)
				return
			}
			r.Count("nas.readonly", 1)
			r.Logf("NAS processed/ read-only for %s", d.Round(10*time.Millisecond))
			r.Sleep(d)
			_ = os.Chmod(processed(r), 0o755)
			r.Logf("NAS processed/ writable again")
		},
		End: func(r *Run) { _ = os.Chmod(processed(r), 0o755) },
	}
}

// vanishingInputs enqueues a job and deletes its source shortly after.
func vanishingInputs(every [2]time.Duration) Injector {
	n := 0
	return Injector{
		Name: "vanishing-input", Interval: every,
		Act: func(r *Run, rng *rand.Rand) {
			n++
			src := r.Clips[rng.IntN(len(r.Clips))]
			rel := fmt.Sprintf("movies/vanishing-%02d%s", n, path.Ext(src.Rel))
			abs := filepath.Join(r.C.NAS, filepath.FromSlash(rel))
			if err := harness.CopyFile(filepath.Join(r.C.NAS, filepath.FromSlash(src.Rel)), abs); err != nil {
				r.Problem("copy input: %v", err)
				return
			}
			id := r.Enqueue(rel)
			r.Tag(id, "vanished")
			time.Sleep(uniform(rng, 0, 2*sec))
			_ = os.Remove(abs)
			r.Count("nas.input_deleted", 1)
			// Decide what is acceptable from what the job was doing when the
			// file disappeared (checked after deleting, so this is conservative).
			st := r.C.Orch.Snapshot()
			j := st.Job(id)
			switch j.State {
			case fakeorch.JobQueued:
				r.Expect(id, fakeorch.JobFailed)
			case fakeorch.JobCompleted:
				r.Expect(id, fakeorch.JobCompleted)
			default: // mid-flight: the open file may still be read to the end
				r.Expect(id, fakeorch.JobCompleted, fakeorch.JobFailed)
			}
			r.Logf("deleted the input of %s while it was %s", id, j.State)
		},
	}
}

// poisonJobs are broken from the start: a path escaping the share and a
// file that never existed.
func poisonJobs(r *Run) {
	for _, src := range []string{"../../etc/hosts", "movies/never-existed.mkv"} {
		id := r.Enqueue(src)
		r.Tag(id, "poison")
		r.Expect(id, fakeorch.JobFailed)
		r.Logf("poison job %s (%s): must fail once, non-retryable", id, src)
	}
}

// requireHits makes an experiment inconclusive (failed) when its fault never
// hit a running job: a crash-recovery experiment that only ever crashed idle
// workers proves nothing about crash recovery, however green it looks.
func requireHits(counter, fault string) func(r *Run, st fakeorch.State) []string {
	return func(r *Run, _ fakeorch.State) []string {
		r.mu.Lock()
		n := r.counts[counter]
		r.mu.Unlock()
		if n == 0 {
			return []string{fmt.Sprintf("inconclusive: no %s hit a worker in the middle of a job, so the hypothesis was never tested (use a longer DURATION or another SEED)", fault)}
		}
		return nil
	}
}

func verifyBrokenJobsFailFast(r *Run, st fakeorch.State) []string {
	var probs []string
	for _, id := range r.Tagged("poison") {
		j := st.Job(id)
		if j == nil {
			continue
		}
		if j.State != fakeorch.JobFailed || j.Failures > 0 || (j.Result != nil && j.Result.Retryable) {
			probs = append(probs, fmt.Sprintf("poison job %s: state %s, %d failed attempts, retryable=%v (want failed on the first attempt, non-retryable)",
				id, j.State, j.Failures, j.Result != nil && j.Result.Retryable))
		}
	}
	for _, id := range r.Tagged("vanished") {
		if j := st.Job(id); j != nil && (j.State == fakeorch.JobDead || j.Failures > 3) {
			probs = append(probs, fmt.Sprintf("job %s with a vanished input looped: state %s after %d failed attempts", id, j.State, j.Failures))
		}
	}
	return probs
}
