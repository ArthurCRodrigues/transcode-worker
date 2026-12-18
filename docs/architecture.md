# Architecture

transcode-worker is a small daemon you install on every computer in the house.
Each one heartbeats a single orchestrator on the LAN (usually the NAS), pulls
transcoding jobs, reads the raw video straight from the NAS share, produces
adaptive HLS (several resolutions, one master playlist) and publishes it back
to the share.

It is **local-first and home-sized**: one orchestrator, a handful of workers,
a trusted LAN. That shapes every trade-off below. No message brokers, no
service mesh, no databases. A worker is one static binary plus ffmpeg.

## Goals

1. **Never lose work, never corrupt output.** A finished transcode is reported
   even if the NAS is rebooting at that moment. A half-written rendition is
   never visible to players. A PC switched off mid-job is noticed and the job
   is handed back.
2. **Be a good houseguest.** ffmpeg runs at low priority. When someone is using
   the PC heavily, the worker reports itself busy and takes no new jobs. Idle
   footprint is a few MB of RAM and roughly zero CPU.
3. **Efficient transcoding.** Decode the source once and encode every rendition
   in a single ffmpeg pass. Use hardware encoders only when they have been
   *proven* to work on this machine. Fall back to software instead of failing.
4. **Runs everywhere, installs in one command.** Linux (x86/ARM, including
   Raspberry Pi), Windows and macOS. Static binaries. `transcode-worker init`
   plus `transcode-worker service install` is the whole setup. Optional mDNS
   discovery means the same config works on every PC.
5. **Proven resilient.** Unit and integration tests, plus a chaos suite that
   injects network, process, ffmpeg and disk faults and checks invariants.

Non-goals: multi-tenant security, internet exposure, horizontal scale beyond a
household, running more than one job at a time per worker.

## Package map

```
cmd/transcode-worker     CLI: run | init | check | probe | service ... | version
cmd/fake-orchestrator    in-memory orchestrator for dev, demos and tests
pkg/protocol             wire contract (importable by a Go orchestrator)
internal/agent           worker runtime: lifecycle, sync loop, job runner, outbox,
                         crash recovery, graceful shutdown
internal/media           ffprobe, encoder verification and selection, single-pass
                         ffmpeg plan, progress parsing, master playlist, atomic
                         NAS publish, scratch cleanup
internal/procutil        child processes: low priority, die-with-parent, kill tree,
                         orphan reaping (per-OS files)
internal/config          defaults < YAML file < WORKER_* env, per-OS paths
internal/orchestrator    HTTP client, error classification (no hidden retries)
internal/store           durable outbox, active-job marker, instance lock
internal/sysstats        CPU/RAM sampling, disk free, hang-proof dir checks
internal/discovery       mDNS/DNS-SD lookup of the orchestrator
internal/keepawake       stop the PC sleeping while (only while) a job runs
internal/backoff         capped exponential backoff with jitter
internal/fsutil          atomic file writes
internal/version         build metadata
internal/testutil        synthetic media fixtures via ffmpeg lavfi
test/fakeorch            fake orchestrator library (used by cmd + tests)
test/chaosproxy          fault-injecting HTTP proxy
test/chaos               chaos experiments + invariant checks (build tag chaos)
test/e2e                 black-box end-to-end tests (build tag integration)
deploy/                  systemd/launchd examples, docker home lab                 (agents C, D)
.github/, Makefile, .golangci.yml, .goreleaser.yaml, scripts/, docs/setup/
```

## Worker lifecycle (internal/agent)

```
start
 ├─ load config, take the state-dir instance lock
 ├─ crash recovery: active-job marker present?
 │     → kill the orphaned ffmpeg (PID + cmdline check), delete scratch and NAS
 │       staging leftovers, enqueue FAILED{retryable, "worker restarted"} to the outbox
 ├─ remove orphaned scratch dirs
 ├─ detect capabilities (test-encode each hardware encoder); retry if ffmpeg is broken
 └─ run concurrently until shutdown:
     sync loop   register (retry forever, backoff and jitter) → every interval: sample
                 load, check the NAS is reachable, POST /sync; 404 → re-register;
                 assignment → runner; cancel_job_id → abort; errors → backoff
     runner      validate → marker → keep-awake → transcode (single pass) →
                 publish → enqueue result → clear marker → wake the control loop
     progress    throttled PATCH while running; 409/410 → abort (job reassigned)
     outbox      (inside the control loop, BEFORE every sync) deliver pending
                 results oldest-first; ack on 2xx, drop on permanent 4xx;
                 survives restarts. Until a result is delivered, syncs keep
                 reporting that job, so the orchestrator never thinks it was lost
shutdown (SIGINT/SIGTERM/service stop)
     stop taking jobs → kill ffmpeg → enqueue FAILED{retryable, "shutting down"}
     → try to flush the outbox for a few seconds → exit (a second signal exits at once)
```

Status reported on every sync: `BUSY/transcoding` while a job runs.
`BUSY/nas_unavailable` if the share is unreachable. `BUSY/ffmpeg_unavailable`.
`BUSY/system_busy` when CPU/RAM are above thresholds while idle. Otherwise `IDLE`.

## Transcoding pipeline (internal/media)

1. **Resolve.** Validate the job. Map share-relative paths into the local NAS
   mount and refuse anything that escapes it.
2. **Probe.** Run `ffprobe -print_format json` (with a timeout) to get the
   duration, size and audio presence.
3. **Plan.** One ffmpeg process:
   `-i in -filter_complex "[0:v:0]split=N[...];[sK]scale=-2:min(H\,ih),format=…[vK]"`,
   then per output: `-map [vK] -map 0:a:0? -c:v ENC -b:v/-maxrate/-bufsize`,
   forced keyframes every segment (aligned across renditions), `-c:a aac -ac 2`,
   `-sn -dn`, `-f hls -hls_playlist_type vod -hls_flags independent_segments`.
   `-progress pipe:1 -nostats`: progress arrives as `key=value` lines on stdout,
   and stderr carries only errors (a bounded ring buffer keeps the tail for the
   error message).
4. **Run.** Low priority, tied to the worker's lifetime, killed as a tree on
   cancel. If a hardware encoder fails, retry once with software encoders.
5. **Master playlist.** `BANDWIDTH`, `RESOLUTION`, written atomically.
6. **Publish.** For each rendition, copy to `<dest>.staging-<job>.<worker>` on
   the NAS (per worker, so two workers that briefly hold the same job never
   collide), then swap it into `<dest>` with renames. The master playlist goes last. Every
   step is retried on transient NAS errors. Scratch is always removed.

## Contracts the agents share

### Config keys / env vars
See `internal/config/config.go`. Env var = `WORKER_` + upper(yaml key):
`WORKER_ORCHESTRATOR_URL`, `WORKER_WORKER_ID`, `WORKER_NAS_MOUNT_PATH`,
`WORKER_TEMP_DIR`, `WORKER_STATE_DIR`, `WORKER_SYNC_INTERVAL`, `WORKER_LOG_LEVEL`,
`WORKER_LOG_FORMAT`, `WORKER_FFMPEG_PATH`, `WORKER_FFPROBE_PATH`, `WORKER_PRIORITY`,
`WORKER_HWACCEL`, `WORKER_AUTH_TOKEN`, … `WORKER_CONFIG` = config file path.

### CLI
```
transcode-worker [run] [--config PATH] [--orchestrator URL] [--nas PATH] [--worker-id ID]
                       [--log-level L] [--log-format text|json]
transcode-worker init --orchestrator URL|auto --nas PATH [--worker-id ID] [--config PATH] [--force]
transcode-worker check   [--config PATH]          # doctor: config, ffmpeg, encoders, NAS rw, disk, orchestrator
transcode-worker probe   [--config PATH] [--json] # verified capabilities
transcode-worker service install|uninstall|start|stop|restart|status [--config PATH]
transcode-worker version
```
Exit codes: 0 ok, 1 runtime failure, 2 usage/config error. SIGINT/SIGTERM
trigger a graceful shutdown (≤ 15 s). A second signal exits immediately.

### Make targets
`build`, `test` (unit, -race), `integration` (tag `integration`), `chaos`
(tag `chaos`; `SEED=`, `DURATION=`), `lint`, `vuln`, `cross`, `fake-orchestrator`,
`homelab-up`, `homelab-down`, `homelab-chaos`.

### Test conventions
* Plain `go test ./...` must pass with or without ffmpeg installed. Tests that
  need ffmpeg call `testutil.RequireFFmpeg(t)`, which skips, or fails when
  `TRANSCODE_REQUIRE_FFMPEG=1` (set in CI). Encodes use tiny lavfi clips and
  finish in well under a second each.
* Build tag `integration`: black-box tests that build and run the real binary
  against the fake orchestrator.
* Build tag `chaos`: fault-injection experiments (minutes). The seed is always
  printed and can be passed back in to reproduce a run.
* Everything must pass `go test -race`. Prefer `testing/synctest` over sleeps
  for timing logic.

### Fake orchestrator (cmd/fake-orchestrator, test/fakeorch)
```
fake-orchestrator --addr :8080 [--nas DIR] [--lease 30s] [--max-attempts 5]
                  [--token SECRET] [--sync-interval N] [--log-format text|json]
POST /admin/jobs          protocol.Job (job_id optional) → 201 {"job_id": "..."}
POST /admin/jobs/quick    {"source": "movies/x.mkv"} → a job with a default 1080p/720p/480p ladder
GET  /admin/state         JSON snapshot of workers and jobs (with full history)
GET  /admin/summary       counts per state, violations
GET  /admin/sources       video files under --nas (for the dashboard's picker)
POST /admin/restart       forget all registrations (simulates an orchestrator restart)
GET|PUT|DELETE /admin/faults   per-endpoint fault injection (used by the chaos suite)
GET  /                    auto-refreshing HTML dashboard
```
Implements every orchestrator responsibility listed in `pkg/protocol`:
reconciliation, leases, attempt IDs, idempotent finalize, 409 for stale
results, a retry cap per job, and verification of the output on the share
before it accepts a `COMPLETED`. It does not advertise itself over mDNS:
point workers at it with an explicit URL, or run Avahi with
`deploy/avahi/transcode-orchestrator.service` on the same machine.
