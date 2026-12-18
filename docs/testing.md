# Testing

transcode-worker is tested in layers, from fast unit tests to a chaos suite
that breaks the network, the NAS, ffmpeg and the worker processes on purpose
and then checks that nothing was lost or corrupted.

## Test layers

| Layer | Where | Build tag | Needs | Typical time |
|---|---|---|---|---|
| Unit | `*_test.go` next to the code | none | Go | seconds |
| ffmpeg-backed unit tests | same packages (`internal/media`, `internal/agent`, ...) | none | ffmpeg + ffprobe; **skipped** without them, **fail** with `TRANSCODE_REQUIRE_FFMPEG=1` | seconds |
| End-to-end | `./test/e2e` | `integration` | ffmpeg | about a minute |
| Chaos | `./test/chaos` | `chaos` | ffmpeg | 30 s to hours (`DURATION`) |
| Docker home lab | `deploy/homelab`, `scripts/homelab-chaos.sh` | none | Docker with compose | minutes |

* **Unit tests** cover packages in isolation. Plain `go test ./...` passes
  with or without ffmpeg installed.
* **End-to-end tests** build the real `transcode-worker` binary and run it as
  a black box against the in-process fake orchestrator (`test/fakeorch`) and
  a temporary directory standing in for the NAS share.
* **Chaos tests** run several workers against the fake orchestrator through
  a fault-injecting proxy (`test/chaosproxy`), inject faults from a seeded
  random schedule, then check invariants. The seed is always printed, so any
  failure can be replayed.
* **The Docker home lab** is the closest thing to a real house: a shared
  "NAS" volume seeded with sample clips, the fake orchestrator behind a
  toxiproxy "LAN", and three worker containers with different CPU/RAM limits
  (`gaming-pc`, `moms-laptop`, `raspberry-pi`). `scripts/homelab-chaos.sh`
  kills, pauses and gracefully stops containers and adds latency,
  blackholes, lost replies and resets on the LAN while jobs run.

## Running the tests

```sh
make test                         # unit tests, -race, shuffled order
make cover                        # unit tests + coverage.out / coverage.html
make integration                  # end-to-end (needs ffmpeg)
make chaos                        # chaos suite, random seed, default duration
make chaos SEED=1234 DURATION=2m  # replay a seed / run longer
make homelab-up                   # start the Docker home lab
make homelab-chaos                # chaos against the home lab (SEED= is passed through)
make homelab-down                 # stop it and delete its volumes
make lint                         # golangci-lint + gofmt check
make vuln                         # govulncheck
make tidy-check                   # go.mod/go.sum tidy? (changes nothing)
```

Running a subset by hand:

```sh
go test -race -run TestPublish ./internal/media/
TRANSCODE_REQUIRE_FFMPEG=1 go test -race ./...     # make sure nothing is silently skipped
go test -race -count=1 -tags integration -run TestCrashRecovery ./test/e2e/
```

`make test` uses `-shuffle=on`; the test output prints the shuffle seed, and
`go test -shuffle=<seed> ...` replays the same order if a test only fails in
one ordering.

To play with a worker by hand, run `make fake-orchestrator NAS=/some/dir`
in one terminal and point a worker at it in another
(`go run ./cmd/transcode-worker run --orchestrator http://localhost:8080 --nas /some/dir`).
Enqueue jobs with `curl` or the dashboard at http://localhost:8080; see
[docs/protocol.md](protocol.md#the-fake-orchestrator).

## What CI runs

[`.github/workflows/ci.yml`](../.github/workflows/ci.yml), on every pull
request and every push to `main`:

| Job | What it does |
|---|---|
| `lint` | gofmt, `go vet`, golangci-lint, govulncheck, `go mod tidy -diff`, actionlint |
| `packaging` | shellcheck on `scripts/*.sh` and `deploy/systemd/*.sh`, PSScriptAnalyzer on `scripts/install.ps1`, launchd plist validation, `goreleaser check` |
| `test` | `go test -race -shuffle=on ./...` on Ubuntu, macOS and Windows, with ffmpeg installed and `TRANSCODE_REQUIRE_FFMPEG=1`; coverage uploaded from Ubuntu |
| `integration` | `go test -race -tags integration ./test/e2e/...` on Ubuntu |
| `chaos-smoke` | `make chaos DURATION=30s` (per experiment) with the fixed seeds `1` and `20240607`, after `test` passes; the chaos report goes to the job summary |
| `build` | Cross-compiles every release target (Linux amd64/arm64/armv7/armv6, Windows amd64/arm64, macOS amd64/arm64, FreeBSD amd64) and reports binary sizes |
| `docker` | Builds the `worker` and `fake-orchestrator` images and validates the home lab compose file |
| `snapshot` | A full GoReleaser run (archives, checksums, .deb/.rpm/.apk) with nothing published |
| `installers` | Runs `scripts/install.sh` (Ubuntu, macOS) and `scripts/install.ps1` (Windows PowerShell 5.1) against that snapshot, served locally, with a fake orchestrator: install, then upgrade, then asserts the service is running and registered |
| `deb-package` | Installs the `.deb` under real systemd (hardened unit, `transcode-worker` user), checks the worker registers, then removes the package |

[`.github/workflows/chaos-nightly.yml`](../.github/workflows/chaos-nightly.yml),
daily (and on demand from the Actions tab, with optional `seed` and
`duration` inputs):

* the chaos suite with a 5-minute fault window per experiment and a **random
  seed, printed in the job summary** together with the exact `make chaos ...`
  line to replay it;
* the Docker home lab chaos run (`make homelab-chaos`), also with its seed in
  the summary;
* on a scheduled failure, a GitHub issue labelled `chaos-nightly` is opened
  (or commented on, if one is already open) with the seed and a link to the run.

[`.github/workflows/release.yml`](../.github/workflows/release.yml), on `v*`
tags: unit and integration tests, then GoReleaser.

## Reproducing a chaos failure

1. Find the seed: it is in the job summary of the failed run (nightly), in
   the job name (`chaos-smoke`), and near the top of the test log
   (`chaos.log` in the uploaded artifact).
2. Replay it with the same duration:

   ```sh
   make chaos SEED=<seed> DURATION=<duration>
   ```

   The seed drives the fault schedule, so the same faults are injected in
   the same order. Timing still varies from machine to machine, so a
   failure that depends on a tight race may need a few runs.
3. Look at the artifacts. With `-chaos.artifacts=DIR` the suite copies the
   logs, state and report of every experiment into `DIR`, and with
   `-chaos.report=FILE` it appends the text reports to `FILE`. CI passes
   both, shows the report in the job summary and uploads everything (plus
   `chaos.log`) when a chaos job fails. Locally:

   ```sh
   make chaos SEED=<seed> DURATION=<duration> CHAOS_FLAGS="-chaos.artifacts=/tmp/chaos-out"
   ```

   `CHAOS_FLAGS` takes any other suite flag too, e.g. `-chaos.race` (worker
   built with the race detector) or `-chaos.workers=5`. `DURATION` is the fault
   window of *each* experiment; `CHAOS_TIMEOUT` (default `60m`) is the overall
   `go test` timeout.

Each experiment leaves this under `-chaos.artifacts=DIR`:

```
DIR/<Experiment>/
  report.txt                 hypothesis, fault counts, recovery time, invariant verdicts, reproduce line
  timeline.txt               every injected fault with its timestamp ("SIGKILL w2 (holding job-17 at 40%)")
  orchestrator-state.json    the fake orchestrator's final job table, with every job's event history
  diagnostics.txt            proxy and orchestrator counters
  w1.log, w2.log, ...        each worker's full log (JSON)
  w1-ffmpeg-events.log, ...  what the chaos ffmpeg shim did on each run (FFmpegChaos, Storm)
```

When an invariant fails, the test output also contains the offenders, the
last events of every job involved and the tail of each worker's log.

## Chaos experiments

### How an experiment runs

Every experiment builds a small "house" from real processes: the fake
orchestrator (`test/fakeorch`) playing the NAS server, a fault-injecting
HTTP proxy (`test/chaosproxy`) playing the LAN, three real `transcode-worker`
processes (`-chaos.workers`), and a temp directory playing the NAS share,
seeded with short generated clips (720p, 1080p, 10-bit, with and without
audio). Then it follows the classic chaos-engineering loop:

1. **Steady state.** A few baseline jobs must complete with no faults. If
   they do not, the system is broken rather than unresilient and the
   experiment aborts.
2. **Hypothesis.** Stated up front, in one sentence, in the report (each
   experiment's is quoted below).
3. **Inject.** For the fault window (`DURATION`, default 90 s) the load
   generator keeps two jobs per worker queued, so workers go straight from
   one job to the next, while the experiment's injectors fire faults at
   random moments.
4. **Recover.** Every fault is switched off and every downed worker is
   powered back on; the clock measures how long the system takes to finish
   every outstanding job on its own (limit `-chaos.recovery`, default 2 m).
5. **Verify.** The [invariants](#invariants) are checked. One violation fails
   the experiment. So does an experiment that never exercised what it set
   out to test: if no power cut (or SIGTERM) hit a worker in the middle of a
   job, WorkerCrashes (or GracefulShutdown) reports itself **inconclusive**
   and fails instead of passing. (An early version passed a run in which
   every power cut had landed on an idle worker, which proved nothing.)

Every random decision (when a fault fires, which worker is hit, what each
proxied request suffers, what each ffmpeg run does, which clip a job uses)
comes from a PCG generator seeded from the experiment name and the master
seed, which is why `SEED=` replays a run. The test also shortens the sync
interval to 1 s, the lease to 5 s (five missed heartbeats) and the worker's
stall timeout to 3 s, so that lease expiries and watchdog kills happen often
in a short run.

### NetworkChaos

Hypothesis: *a flaky LAN delays work but never loses or corrupts it.*

For the whole window, every request through the proxy independently gets
latency (30 %, 20 ms + up to 200 ms), a 502 or 503 (5 %), a connection reset
(4 %), a blackhole that holds the request for up to 6 s (2 %), its response
dropped **after** the orchestrator handled it (5 %), or a truncated or garbled
response body (4 %). On top of that, every 8–16 s the LAN is cut completely
for 1–8 s; cuts longer than the 5 s lease make the orchestrator requeue a job
while its worker keeps transcoding, which is exactly the "two workers, one
job" case. Watch liveness, protocol and partial-output invariants.

### OrchestratorRestarts

Hypothesis: *the orchestrator restarting makes workers re-register and carry
on; no job is lost or stuck.*

Every 6–12 s the fake orchestrator restarts. It always forgets every worker
registration (workers then get 404 on sync and must re-register at once); in
40 % of restarts it also forgets which worker holds which job, so jobs that
are still running must be recovered by reconciliation and lease expiry.

### LostResponses

Hypothesis: *when the orchestrator commits an assignment or a result and the
answer is lost, reconciliation requeues the assignment and result retries are
idempotent.*

The orchestrator applies the request and then drops the connection instead
of answering: 25 % of syncs (some of which carried a job the worker never
sees), 20 % of registers and progress updates, 30 % of finalizes (so the
worker resends a result the orchestrator already has), plus 3 % plain errors.
This is the subtlest experiment: it is where at-least-once delivery and
idempotent finalize are proven.

### WorkerCrashes

Hypothesis: *a PC losing power mid-job and booting later loses nothing.*

Every 3–8 s a worker gets SIGKILL (80 % of the time one that is
transcoding), with no chance to clean up. It is powered back on 0.5–6 s later
with the same state directory, so crash recovery has to find the job marker,
kill the orphaned ffmpeg (if it outlived its parent), remove scratch and NAS
staging leftovers, and report the attempt as FAILED, retryable. Watch the
orphan, clean-state and partial-output invariants.

### GracefulShutdown

Hypothesis: *shutting a PC down mid-job exits within 15 s with code 0 and hands
the job back at once instead of making the orchestrator wait for the lease.*

Every 5–10 s a worker (90 % of the time a busy one) gets SIGTERM. The
experiment checks three extra things every time: the exit code is 0, the
process is gone within 15 s, and the orchestrator received the job back
(FAILED, retryable) before the worker exited, without the lease expiring.
The worker is restarted 0.5–3 s later. Unix only (Windows has no SIGTERM).

### FFmpegChaos

Hypothesis: *ffmpeg crashing, hanging or failing outright is contained.*

Workers run `test/chaos/chaosffmpeg`, a shim that stands in for ffmpeg: it
runs the real ffmpeg, but per run and from a seed, after 50–800 ms it may
crash it (15 %), hang (8 %: stops the real encoder with SIGSTOP and ignores
SIGTERM itself, so only the stall watchdog and a SIGKILL of the whole process
tree can end it), or exit with an error before encoding (12 %). Failures must
come back as retryable, hung encoders must be killed after the 3 s stall
timeout, and nothing half-encoded may be published. The shim logs what it
did on every run, so the report can be cross-checked.

### NASFaults

Hypothesis: *a share that turns read-only delays publishing without corrupting
it; a missing or vanished input fails its job once instead of looping.*

Every 8–16 s the share's output directory becomes read-only for 2–6 s (as if
the NAS remounted it read-only after an error), which hits workers in the
middle of publishing. Every 6–14 s a job is queued whose input is deleted
0–2 s later, and a few "poison" jobs (missing file, bad spec) are queued at
the start. Extra check: broken jobs must fail **once**, as non-retryable,
and never bounce around the house. The read-only fault is skipped when the
test runs as root (chmod does not stop root). Unix only.

### Storm

Hypothesis: *everything at once, at lower rates, and the system still
converges.*

Network faults at half the NetworkChaos rates, a partition every 15–30 s, an
orchestrator restart every 12–25 s, a power cut every 6–15 s, and ffmpeg
faults at about half the FFmpegChaos rates, all overlapping. This is the
experiment that finds interactions, such as a result resent after a restart,
for a job that was meanwhile reassigned, while the LAN drops packets.

## Invariants

Together these are the steady-state hypothesis. All of them are checked at
the end of every experiment (after recovery and a short quiet period); the
fake orchestrator also records protocol violations as they happen, and the
harness samples each worker's memory every few hundred milliseconds.

### Liveness

Every job reaches a terminal state within the recovery deadline, and the
**right** one: valid jobs end `COMPLETED`, broken ones (poison and vanished
inputs) end `FAILED`, and nothing ends dead after hitting the retry cap. A
job that "succeeded" by failing would not count. Checked from the fake
orchestrator's job table.

### Output integrity

For every completed job the checker reads the master playlist on the share,
then every rendition playlist it lists, checks that each playlist is complete
(`#EXT-X-ENDLIST`) and that every segment it references exists and is not
empty, and runs `ffprobe` on every rendition: it must be H.264 at the
expected height (the requested height, or the source's if that is smaller,
because the worker never upscales). The fake orchestrator also runs a
lighter version of this check **before** it accepts a `COMPLETED` result, so
a worker claiming success for broken output is a protocol violation.

### No visible partial output

After the run the whole share is walked: no `*.staging-*` or `*.old-*`
directories and no `.*.tmp-*` files may remain. Combined with the integrity
check (a master playlist only ever points at complete renditions), this
shows that publishing was atomic even when workers were killed or the share
turned read-only in the middle of it.

### No orphan ffmpeg

The process table is scanned for any process whose command line mentions one
of the workers' scratch directories (ffmpeg, ffprobe or the chaos shim). On
Linux workers are additionally started with a parent-death signal, but the
scan does not rely on it: it is what catches an ffmpeg that survived a
SIGKILLed worker and was not cleaned up by crash recovery.

### No leftovers in temp or outbox

Each worker's temp directory must contain no job scratch directories and
each state directory an empty outbox: every result was delivered or
deliberately dropped, and nothing is waiting to be retried.

### No protocol violations

The fake orchestrator checks every request against the
[protocol](protocol.md) and records violations: missing or wrong headers,
progress or results for jobs the worker does not hold (beyond the allowed
late duplicates), a `COMPLETED` whose output fails verification,
contradictory results for the same attempt (`COMPLETED` then `FAILED`),
taking a job while reporting `BUSY`, and so on. The list must be empty.

### Workers alive and RSS bounded

Every worker that the experiment did not deliberately take down is still
running and never exited by itself; no worker log contains `panic:`,
`fatal error:` or `WARNING: DATA RACE` (run with `-chaos.race` to build the
worker with the race detector); and each worker's peak resident memory stays
under 100 MB (`-chaos.rss-limit-mb`; ten times that with `-chaos.race`). In practice it peaks around 13–14 MB,
about 46 MB with the race detector.

## Writing tests

* Plain `go test ./...` must pass with or without ffmpeg. Tests that need
  ffmpeg call `testutil.RequireFFmpeg(t)` first: it skips when ffmpeg is
  missing, and fails instead when `TRANSCODE_REQUIRE_FFMPEG=1` (as in CI).
* Generate media with the `internal/testutil` helpers (tiny lavfi clips),
  never commit video files. Each encode should finish well under a second.
* Everything must pass `go test -race`.
* Prefer `testing/synctest` over `time.Sleep` for timing logic (backoff,
  leases, stall timeouts). Real sleeps make tests slow and flaky.
* Slow or environment-heavy tests go behind a build tag: `integration` for
  black-box tests of the real binary, `chaos` for fault injection. Keep the
  tag on the first line of the file (`//go:build integration`).
* Tests must clean up after themselves (`t.TempDir()`, `t.Cleanup`) and must
  not depend on test order (`-shuffle=on` is always used).
* Tests run on Linux, macOS and Windows in CI: build paths with
  `filepath.Join`, and do not assume `/tmp`, signals or shell tools that
  Windows does not have.
