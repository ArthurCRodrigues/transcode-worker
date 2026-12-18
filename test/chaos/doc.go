// Package chaos holds the chaos-engineering suite for transcode-worker
// (build tag chaos). It runs real worker processes against the fake
// orchestrator and deliberately breaks things while they work.
//
// # Method
//
// Every experiment follows the classic chaos-engineering loop:
//
//  1. Steady state. Start a small "house" (fake orchestrator on the NAS, a
//     chaos proxy on the LAN, N worker processes, a NAS directory with
//     generated clips) and prove it works without faults: a few baseline
//     jobs must complete. A failure here means the system is broken, not
//     unresilient, and the experiment aborts.
//  2. Hypothesis. Whatever we inject, once the faults stop the system
//     converges to the steady state on its own (the invariants below).
//  3. Inject. For the fault window (-chaos.duration) keep the workers busy
//     with a stream of jobs while injectors fire randomly-timed faults:
//     network faults (latency, 502/503, resets, blackholes, lost responses,
//     corrupted bodies, partitions), orchestrator restarts (with and without
//     losing assignments), lost responses after the orchestrator committed
//     an assignment or a result, worker power cuts (SIGKILL) and restarts,
//     graceful shutdowns (SIGTERM) mid-job, ffmpeg crashes/hangs/failures
//     (via the chaosffmpeg shim), a read-only NAS and vanishing inputs.
//  4. Recover. Turn every fault off, restart workers that were killed, and
//     measure how long the system takes to finish every job.
//  5. Verify. Check the invariants. Any violation fails the experiment and
//     dumps job histories, the fault timeline and worker log tails.
//
// # Invariants (the steady-state hypothesis)
//
//	liveness       every job reaches a terminal state within the recovery
//	               deadline, and each ends as expected (valid jobs completed,
//	               broken jobs failed after one attempt, never "dead")
//	integrity      every completed job's master and rendition playlists are
//	               complete, every segment exists and is non-empty, and
//	               ffprobe sees h264 at the right height in every rendition
//	no partials    no *.staging-* / *.old-* dirs or .*.tmp-* files on the NAS
//	no orphans     no process whose command line mentions a worker scratch dir
//	clean state    no job scratch dirs left, every outbox empty
//	protocol       no violations recorded by the fake orchestrator (bogus
//	               COMPLETED, contradictory results, missing headers, ...)
//	health         every worker still running, no unexpected exits, no
//	               panics or data races in the logs, RSS below the limit
//
// # Reproducibility
//
// The master seed is always printed. Each experiment derives its seed from
// it and its name, and every random choice (fault timing, targets, proxy
// decisions, ffmpeg faults, job mix) comes from seeded PCG generators, so
// -chaos.seed=N replays the same fault schedule. OS scheduling still varies,
// so a replay is the same storm, not the same interleaving.
//
//	go test -tags chaos -v -timeout 30m ./test/chaos/ -args -chaos.seed=42 -chaos.duration=90s
//	go test -tags chaos -v ./test/chaos/ -run 'TestChaos/WorkerCrashes$' -args -chaos.seed=42
package chaos
