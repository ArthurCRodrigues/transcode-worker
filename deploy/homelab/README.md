# Home lab: a whole house in Docker

Try transcode-worker on one machine before you install it on every PC, and
break it on purpose to see it recover. The lab simulates a home with a NAS,
the orchestrator and three PCs of very different strength, all on a "LAN"
you can make misbehave.

```
                         your browser: http://localhost:8080
                                       |
 +--------------------+      +------------------+      +--------------------------+
 | NAS  (volume nas)  |------|  orchestrator    |<-----|  toxiproxy = "the LAN"   |
 |  movies/  (input)  |      |  fake, in-memory |      |  orchestrator :18080     |
 |  processed/ (HLS)  |      +------------------+      |  API: localhost:8474     |
 +--------------------+                                +--------------------------+
     ^ mounted at /nas by every PC                        ^ heartbeats, jobs, results
     |                                                    |
     +------------+-------------------+-------------------+
     |            |                   |
  gaming-pc    moms-laptop      raspberry-pi
  4 CPUs       1 CPU            0.5 CPU, 384 MB RAM, idle priority
```

* **nas-init** runs once: it creates `movies/` with four short generated clips
  (720p and 360p, H.264/AAC) and `processed/`, and gives the share to the
  worker user (uid 10001).
* **orchestrator** is `cmd/fake-orchestrator`: queue, leases, retries and a
  small dashboard. It keeps jobs in memory, so restarting its container
  forgets them.
* **toxiproxy** sits between the PCs and the orchestrator so network faults
  can be injected without touching any container.
* **gaming-pc, moms-laptop, raspberry-pi** run the real worker image (the
  binary plus ffmpeg). Each one has its own state volume, so its outbox and
  job marker survive restarts, just like on a real PC.

## Quick start

From the repo root:

```sh
docker compose -f deploy/homelab/docker-compose.yml up -d --build   # or: make homelab-up
```

Open <http://localhost:8080> and add a job with the dashboard form, or:

```sh
curl -X POST localhost:8080/admin/jobs/quick \
  -d '{"source":"movies/family-trip.mp4","renditions":["720p","480p","360p"]}'
```

The sample clips are `family-trip.mp4`, `birthday.mkv`, `cat-on-piano.mp4`
and `school-play.mkv`. Handy endpoints:

```sh
curl localhost:8080/admin/summary          # one-line overview
curl localhost:8080/admin/state | jq       # every worker and job, with full history
```

## Where the output goes

Each job is published to `processed/<movie>/` on the NAS volume: one folder
per rendition (`720p/index.m3u8` plus segments) and a `master.m3u8`.

```sh
docker compose -f deploy/homelab/docker-compose.yml exec gaming-pc ls -R /nas/processed
docker run --rm -v homelab_nas:/nas alpine ls -R /nas/processed
```

To watch a result, copy it out and open `master.m3u8` in VLC or mpv:

```sh
docker run --rm -v homelab_nas:/nas -v "$PWD:/out" alpine cp -r /nas/processed /out/
```

## Watching it work

```sh
docker compose -f deploy/homelab/docker-compose.yml logs -f gaming-pc moms-laptop raspberry-pi
docker compose -f deploy/homelab/docker-compose.yml logs -f orchestrator
docker stats   # the Pi really is slow, and an idle worker uses a few MB of RAM
```

Set `HOMELAB_LOG_LEVEL=debug` before `up` for chatty workers.

## Breaking things by hand

Shorthand used below: `alias lab='docker compose -f deploy/homelab/docker-compose.yml'`.
Enqueue a couple of jobs first so there is something to interrupt.

| What happens in a real house          | Command                                     |
|---------------------------------------|---------------------------------------------|
| Mom closes the laptop lid (sleep)     | `lab pause moms-laptop`, later `lab unpause moms-laptop` |
| Power cut on the gaming PC            | `lab kill gaming-pc`, later `lab start gaming-pc` |
| Someone shuts the Pi down properly    | `lab stop raspberry-pi` (SIGTERM, graceful), then `lab start raspberry-pi` |
| The NAS reboots (orchestrator forgets the workers) | `curl -X POST localhost:8080/admin/restart` |
| ...and also forgets who was doing what | `curl -X POST 'localhost:8080/admin/restart?lose_assignments=true'` |

(`lab start` first re-runs the quick, idempotent nas-init check; that is normal.)

A PC that stops heartbeating loses its job after the 10 s lease and someone
else picks it up. When it comes back it cleans up after itself and reports
the interrupted attempt.

Network faults go through the toxiproxy API (port 8474). The proxy is called
`orchestrator`:

```sh
T=localhost:8474/proxies/orchestrator
# Congested Wi-Fi: +1.5 s per reply
curl -X POST $T/toxics -d '{"name":"slow","type":"latency","stream":"downstream","attributes":{"latency":1500,"jitter":500}}'
# Wi-Fi stalls: requests vanish and connections hang
curl -X POST $T/toxics -d '{"name":"stall","type":"timeout","stream":"upstream","attributes":{"timeout":0}}'
# Replies get lost: the orchestrator acts on the request, the PC never hears back
curl -X POST $T/toxics -d '{"name":"lost","type":"timeout","stream":"downstream","attributes":{"timeout":0}}'
# Flaky router: connections reset
curl -X POST $T/toxics -d '{"name":"rst","type":"reset_peer","stream":"upstream","attributes":{"timeout":100}}'
# Unplug the network entirely, then plug it back in
curl -X POST $T -d '{"enabled":false}'
curl -X POST $T -d '{"enabled":true}'
# Remove one toxic / everything
curl -X DELETE $T/toxics/slow
curl -X POST localhost:8474/reset
```

The fake orchestrator can also misbehave at the HTTP level: answer errors, or
do the work and then lose the reply.

```sh
curl -X PUT localhost:8080/admin/faults \
  -d '{"sync":{"drop_response_rate":0.3},"finalize":{"drop_response_rate":0.5,"error_rate":0.2}}'
curl -X DELETE localhost:8080/admin/faults
```

Note: avoid `lab restart orchestrator`. It is in-memory, so that wipes the
job table. Use `/admin/restart` to simulate a NAS reboot.

## The chaos script

`scripts/homelab-chaos.sh` (or `make homelab-chaos`) automates all of the
above. It starts a **fresh** lab (it runs `down -v` first), enqueues jobs (half
up front, the rest trickling in like uploads), and spends a while doing random
damage: latency, stalls, lost replies, resets, slow links, cut-off replies,
partitions, power cuts, sleep, graceful reboots, orchestrator restarts and a
flaky API. Then it heals everything and checks that:

* every job completed (none failed, none dead) within the recovery timeout,
* the orchestrator saw no protocol violations,
* no half-published `*.staging-*` / `*.old-*` folders are left on the NAS,
* every job's HLS output is complete (master, playlists, segments),
* all three PCs are running and none crashed on its own,
* graceful stops finished within the grace period.

```sh
scripts/homelab-chaos.sh                                   # defaults: 8 jobs, 3 minutes of chaos
make homelab-chaos SEED=4242 DURATION=2m                   # same thing through make
JOBS=4 DURATION=60s scripts/homelab-chaos.sh              # quicker
SEED=4242 scripts/homelab-chaos.sh                         # replay a run's fault schedule
DURATION=0 scripts/homelab-chaos.sh                        # plain end-to-end smoke test
KEEP_UP=1 scripts/homelab-chaos.sh                         # leave the lab up to poke at it
```

| Knob | Default | Meaning |
|------|---------|---------|
| `JOBS` | 8 | jobs to transcode |
| `DURATION` | 3m | how long to inject faults: `90`, `90s`, `3m`, `3m30s` (`CHAOS_SECONDS` is an alias in seconds; `DURATION` wins) |
| `RECOVERY_TIMEOUT` | 300 | seconds allowed after healing for all jobs to finish |
| `SEED` | random | seed of the fault schedule; always printed |
| `KEEP_UP` | 0 | `1` leaves the lab running at the end |
| `NO_BUILD` | 0 | `1` skips rebuilding the images |
| `ARTIFACTS_DIR` | unset | always save container logs, `/admin/state`, `/admin/summary` and the fault timeline there |
| `ORCH_URL`, `TOXI_URL` | `http://127.0.0.1:8080`, `:8474` | where to reach the lab |
| `DOCKER` | docker | container CLI |

The same `SEED` replays the same sequence of faults with the same bash version
(bash's random generator changed between 3.2 and 5.x). Timing inside the
system still varies from run to run. `jq` makes the final report richer
(per-job attempts, requeues, duplicate results) but is not required. The
script runs on Linux and macOS (bash 3.2 or newer).

Exit status: 0 when every invariant held, 1 when one failed (the last log lines
of every PC are printed), 2 when the lab could not be set up.

## Tearing down

```sh
docker compose -f deploy/homelab/docker-compose.yml down -v   # or: make homelab-down
```

`-v` deletes the NAS and state volumes. Leave it out to keep the clips and
results for next time.

## Tweaks and troubleshooting

* Ports are published on 127.0.0.1 only. `HOMELAB_BIND=0.0.0.0` exposes them
  to your LAN; `HOMELAB_ORCH_PORT` / `HOMELAB_TOXI_PORT` change them.
* Docker refuses a CPU limit above your machine's CPU count. On a 2-CPU
  machine use `HOMELAB_GAMING_PC_CPUS=2`.
* CPU and memory limits need cgroups v2 with the cpu controller available
  (the default on current Docker Desktop and Linux distributions; rootless
  Docker/Podman may need cgroup delegation enabled).
* Podman: `DOCKER=podman scripts/homelab-chaos.sh` uses `podman compose`.
  The toxiproxy config mount already carries the SELinux `z` flag.
* Want a real ARM Pi? Add `platform: linux/arm64` to `raspberry-pi` (needs
  qemu binfmt and is very slow).
* `HOMELAB_WORKER_IMAGE` / `HOMELAB_ORCH_IMAGE` point the lab at prebuilt
  images (combine with `NO_BUILD=1` in CI).
