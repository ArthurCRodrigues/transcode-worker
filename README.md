# transcode-worker

[![CI](https://github.com/ArthurCRodrigues/transcode-worker/actions/workflows/ci.yml/badge.svg)](https://github.com/ArthurCRodrigues/transcode-worker/actions/workflows/ci.yml)
[![Chaos (nightly)](https://github.com/ArthurCRodrigues/transcode-worker/actions/workflows/chaos-nightly.yml/badge.svg)](https://github.com/ArthurCRodrigues/transcode-worker/actions/workflows/chaos-nightly.yml)

Turn every computer in your house into a video transcoder for your home media
server. You drop a raw movie on the NAS; whichever PC is free (yours, your
mom's, your brother's, a Raspberry Pi) picks up the job, reads the file
straight from the NAS share, encodes it into adaptive HLS (several resolutions
plus a master playlist) with ffmpeg, and publishes the result back to the
share. When someone sits down to game, that PC quietly stops taking jobs.

It is **local-first and home-sized**: one orchestrator on your LAN, a handful of
workers, no cloud, no message broker, no database. A worker is a single static
binary plus ffmpeg.

```
                      +--------------------------------------+
                      |  NAS                                 |
                      |   orchestrator  (job queue, leases)  |
                      |   share: /movies/raw  /movies/hls    |
                      +--------------------------------------+
                         ^   |  HTTP (LAN)        ^   ^
          register, sync |   | job assignment     |   |  SMB / NFS: read the raw
          progress, done |   v                    |   |  file, publish the HLS
       +-----------------+---+----+     +---------+---+-------------+
       |  your PC        |   |    |     |  mom's PC   |  Raspberry Pi |
       |  transcode-worker  ffmpeg |     |  transcode-worker ...       |
       +--------------------------+     +-----------------------------+
```

This repository is the **worker**. The orchestrator is yours to build (or
plug into your media server); it only has to speak the small HTTP protocol in
[docs/protocol.md](docs/protocol.md). A complete in-memory
[fake orchestrator](#try-it-without-an-orchestrator) ships with every release
for trying things out.

## Features

- **Verified hardware encoding, with fallback.** At startup the worker runs a
  real test encode on every hardware encoder ffmpeg claims to have (NVENC, Quick
  Sync, VAAPI, VideoToolbox, AMF, V4L2 on the Pi) and advertises only the ones
  that work. If a hardware encode crashes mid-job, it retries in software.
- **Single-pass multi-rendition HLS.** The source is decoded once and every
  rendition is encoded in the same ffmpeg run, with keyframes aligned across
  renditions. Never upscales.
- **Durable results.** Finished jobs are written to an on-disk outbox and
  delivered until the orchestrator acknowledges them, so a result survives a
  NAS reboot, a Wi-Fi drop or a worker restart.
- **No half-written output.** Renditions are staged next to their destination
  and swapped in with renames; the master playlist goes last. Players never
  see a partial transcode.
- **Crash recovery.** If a PC is switched off mid-job, the next start kills
  any orphaned ffmpeg, cleans up leftovers and reports the job as retryable.
  The orchestrator hands it to another worker in the meantime.
- **A good houseguest.** ffmpeg runs at low priority. While the PC is busy
  (CPU or RAM above a threshold) the worker reports itself `BUSY` and takes no
  new jobs. While a job runs it keeps the PC from going to sleep, and only
  then. Idle, it uses about 11 MB of RAM and roughly zero CPU (measured:
  20 ms of CPU time per minute).
- **Zero-config discovery.** `orchestrator_url: auto` finds the orchestrator on
  the LAN with mDNS, so the same config works on every PC.
- **Runs everywhere.** Linux (x86-64, ARM64, ARMv7, ARMv6 / Raspberry Pi),
  Windows (x64, ARM64), macOS (Intel, Apple Silicon), FreeBSD. One command
  installs it as a systemd, launchd or Windows service.
- **Chaos-tested.** Besides unit and end-to-end tests, a chaos suite kills
  workers, drops, delays and corrupts HTTP responses, restarts the
  orchestrator, crashes and hangs ffmpeg and makes the NAS read-only, then
  checks that every job still finishes, with intact output, no leftovers and
  no orphaned processes. See [docs/testing.md](docs/testing.md).

## Quick start

You need: the NAS share mounted on the PC, ffmpeg installed, and the address of
your orchestrator (or `auto` if it advertises itself with mDNS).

**Linux and macOS**: one line installs, configures and starts the service:

```sh
curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh \
  | sh -s -- --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
```

**Windows**: in PowerShell opened with *Run as administrator* (it asks the
questions, including which account the service should use to reach the NAS):

```powershell
irm https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.ps1 | iex
```

Run the same command again later to upgrade. It verifies the download's
SHA-256, keeps your config and restarts the service.

**Debian, Ubuntu, Raspberry Pi OS, Fedora, Alpine**: `.deb`, `.rpm` and
`.apk` packages are attached to every
[release](https://github.com/ArthurCRodrigues/transcode-worker/releases); they
install a hardened systemd unit and a dedicated `transcode-worker` user. See
[docs/setup/linux.md](docs/setup/linux.md).

**By hand**: download the archive for your platform from the releases page,
then:

```sh
sudo transcode-worker init --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
sudo transcode-worker service install
sudo transcode-worker service start
sudo transcode-worker check      # diagnoses config, ffmpeg, encoders, NAS access, disk, orchestrator
```

Per-platform details (NAS mounts, permissions, GPU access, sleep settings):
[Linux and Raspberry Pi](docs/setup/linux.md) |
[Windows](docs/setup/windows.md) |
[macOS](docs/setup/macos.md).

### Try it without an orchestrator

Every release archive also contains `fake-orchestrator`, an in-memory
orchestrator with a small web dashboard. Run it on the NAS (or any machine that
sees the share) and point the workers at it:

```sh
fake-orchestrator --addr :8080 --nas /srv/media
# then open http://<that-machine>:8080 and queue a job
```

## Configuration

`transcode-worker init` writes the config file; every key is documented in
[config-example.yml](config-example.yml). Any key can also be set with an
environment variable `WORKER_<KEY>` (for example `WORKER_NAS_MOUNT_PATH`).

| Key | Default | What it does |
|---|---|---|
| `orchestrator_url` | (required) | `http://host:port` of the orchestrator, or `auto` (mDNS) |
| `nas_mount_path` | (required) | where the NAS share is mounted on this PC (`/mnt/nas`, `/Volumes/media`, `\\NAS\media`) |
| `worker_id` | hostname | name shown by the orchestrator |
| `auth_token` | none | shared secret sent as a bearer token |
| `temp_dir` | `/var/tmp/transcode-worker` (Linux), `<temp>/transcode-worker` elsewhere | local scratch space for encoding (use a fast local disk) |
| `state_dir` | per OS | outbox of undelivered results and the job marker |
| `sync_interval` | `5s` | heartbeat and job poll period |
| `hwaccel` | `auto` | `auto`, `none`, or a list such as `nvenc,qsv` |
| `encoder_fallback` | `true` | fall back to another encoder of the same codec |
| `priority` | `low` | ffmpeg CPU priority: `low`, `idle`, `normal` |
| `max_threads` | `0` | cap ffmpeg threads (0 = ffmpeg decides) |
| `busy_cpu_percent` / `busy_ram_percent` | `85` / `90` | stop taking jobs while the PC is this busy |
| `stall_timeout` | `5m` | abort a job when ffmpeg stops making progress |
| `prevent_sleep` | `true` | keep the PC awake while (only while) a job runs |
| `log_level` / `log_format` | `info` / `text` | logging |

## How a job flows

1. The worker **registers** with the orchestrator, listing the encoders that
   passed its test encode.
2. Every few seconds it **syncs**: a heartbeat with its status (`IDLE` or
   `BUSY` with a reason) and load. When it is idle, the sync response may
   carry a **job**.
3. It probes the source on the share, runs **one ffmpeg pass** for all
   renditions into local scratch space, and reports **progress**.
4. It **publishes** each rendition to the share atomically, then the master
   playlist.
5. It **finalizes** the job (result saved to disk first, retried until
   acknowledged) and goes back to idle.

If a worker disappears, the orchestrator notices the missing heartbeats and
requeues the job. The full contract, including what the orchestrator must do,
is in [docs/protocol.md](docs/protocol.md).

## Testing and chaos engineering

| Layer | Command | What it covers |
|---|---|---|
| Unit | `make test` | every package, with the race detector; ffmpeg tests use tiny generated clips |
| End-to-end | `make integration` | the real binary against the fake orchestrator |
| Chaos | `make chaos` | fault injection for minutes at a time, with invariant checks |
| Home lab | `make homelab-up`, `make homelab-chaos` | a NAS, an orchestrator and several workers in Docker, attacked with kills, pauses and network cuts |

Each chaos run is driven by a **seed**. The seed is printed at the start, and
`make chaos SEED=<n>` replays the same sequence of faults, so a failure seen in
CI can be reproduced on your desk. CI runs a short chaos smoke test on every
pull request and a longer run with a random seed every night. Details:
[docs/testing.md](docs/testing.md).

## Development

Requires Go (see `go.mod`) and, for most tests, ffmpeg.

```sh
make help               # list targets
make build              # bin/transcode-worker and bin/fake-orchestrator
make test               # unit tests (-race)
make lint               # golangci-lint + gofmt
make integration        # end-to-end tests
make chaos SEED=42      # chaos suite, replaying seed 42
make cross              # every release target into dist/
make fake-orchestrator  # local orchestrator on :8080
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and the design notes in
[docs/architecture.md](docs/architecture.md).

## License

[MIT](LICENSE)
