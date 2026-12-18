# Worker protocol

This is the HTTP/JSON contract between a transcode worker and the
orchestrator (usually the NAS). The source of truth is
[`pkg/protocol/protocol.go`](../pkg/protocol/protocol.go); it only depends on
the standard library, so an orchestrator written in Go can import it:

```go
import "github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
```

A working reference implementation is the fake orchestrator
([`test/fakeorch`](../test/fakeorch), run with
[`cmd/fake-orchestrator`](../cmd/fake-orchestrator)). See
[The fake orchestrator](#the-fake-orchestrator) below.

## Overview

* **Pull model.** Workers always call the orchestrator; the orchestrator never
  calls a worker. Workers only need outbound access to the orchestrator, so no
  firewall changes are needed on the family PCs.
* **One job per worker.** A worker runs at most one job at a time.
* **Sync is everything.** Every few seconds (default 5 s) a worker POSTs a sync.
  It is the heartbeat, it renews the lease of the job the worker is running,
  and its response is how the worker gets a new job.
* **Files go through the share, not HTTP.** Jobs name files by their path on
  the NAS share. The worker reads the source straight from its local mount of
  the share and publishes the HLS output back to it.

```
worker                                        orchestrator
  | POST /api/v1/workers/register  ------------>  |   once at startup, and after a 404 on sync
  | POST /api/v1/workers/sync      ------------>  |   every sync interval
  |                                <------------  |   {"ack": true, "assigned_job": {...}}
  | PATCH /api/v1/jobs/{id}        ------------>  |   progress, best effort
  | POST /api/v1/jobs/{id}/finalize ----------->  |   result, retried until acknowledged
```

## Conventions

* Request and response bodies are JSON (`Content-Type: application/json`).
* Every worker request carries these headers:

| Header | Value |
|---|---|
| `X-Worker-ID` | the worker's id (same as `worker_id` in the body) |
| `X-Protocol-Version` | `1` |
| `User-Agent` | `transcode-worker/<version> (<os>/<arch>)`, e.g. `transcode-worker/v2.0.0 (linux/arm64)` |
| `Authorization` | `Bearer <token>`, only when the worker has `auth_token` configured |

* Paths inside jobs and results are **relative to the share root** and use
  forward slashes, so one job works on Linux, macOS and Windows workers
  whatever their mount point (`/mnt/nas`, `/Volumes/media`, `\\NAS\media`).
  A leading `/` is tolerated and ignored.
* Unknown JSON fields should be ignored by both sides.

## Endpoints

### POST /api/v1/workers/register

Sent once at startup (retried forever with backoff and jitter until it
succeeds) and again whenever a sync answers 404.

Request (`RegisterRequest`):

```json
{
  "worker_id": "brothers-pc",
  "capabilities": ["h264", "hevc", "libx264", "libx265", "h264_nvenc", "hevc_nvenc", "nvenc", "720p", "1080p", "4k"],
  "info": {
    "version": "v2.0.0",
    "os": "windows",
    "arch": "amd64",
    "hostname": "BROTHERS-PC",
    "cpu_cores": 16,
    "ram_total_mb": 32768,
    "ffmpeg_version": "7.1",
    "encoders": ["libx264", "libx265", "h264_nvenc", "hevc_nvenc"],
    "hw_accels": ["nvenc"]
  }
}
```

`capabilities` is a flat tag list for simple schedulers. Only encoders that
passed a real test encode on this machine are listed, both in `capabilities`
and in `info.encoders`.

Response (`RegisterResponse`, optional; an empty body is fine):

```json
{ "sync_interval_sec": 10 }
```

`sync_interval_sec`, when greater than 0, overrides the worker's configured
sync interval.

### POST /api/v1/workers/sync

Sent every sync interval. Heartbeat, lease renewal and job assignment in one.

Request (`SyncRequest`) from an idle worker:

```json
{
  "worker_id": "brothers-pc",
  "status": "IDLE",
  "hardware_stats": { "cpu_percent": 12.5, "ram_percent": 41.0, "is_busy": false }
}
```

From a worker running a job:

```json
{
  "worker_id": "brothers-pc",
  "status": "BUSY",
  "status_reason": "transcoding",
  "hardware_stats": { "cpu_percent": 97.1, "ram_percent": 48.3, "is_busy": true },
  "current_job_id": "holiday-2024",
  "current_job_progress": 42.5
}
```

`status_reason`, `current_job_id` and `current_job_progress` are omitted when
empty. `hardware_stats.is_busy` means "above this worker's configured
thresholds".

Response (`SyncResponse`):

```json
{ "ack": true }
```

or, to hand an idle worker a job (see [Job specification](#job-specification)):

```json
{ "ack": true, "assigned_job": { "job_id": "holiday-2024", "...": "..." } }
```

or, to stop a job:

```json
{ "ack": true, "cancel_job_id": "holiday-2024" }
```

* `assigned_job` is only honoured when the worker reported `IDLE` in that
  same sync. Never assign to a `BUSY` worker.
* `cancel_job_id` makes the worker abort that job if it is running it. No
  finalize is sent for a cancelled job.

### PATCH /api/v1/jobs/{job_id}

Best-effort progress while a job runs (throttled by the worker). Losing some
of these is harmless.

Request (`JobUpdateRequest`):

```json
{
  "worker_id": "brothers-pc",
  "attempt_id": "holiday-2024#1",
  "status": "PROCESSING",
  "progress": 42.5,
  "current_fps": 143.2,
  "speed": 5.8,
  "eta_sec": 371
}
```

`progress` is 0-100. `speed` is media seconds per wall-clock second (1.0 =
realtime). `current_fps`, `speed` and `eta_sec` are omitted when unknown.

The response body is ignored; only the status code matters (the fake
orchestrator answers `{"ack": true}`). Answer **409 or 410** if this worker
no longer holds the job: the worker aborts it.

### POST /api/v1/jobs/{job_id}/finalize

The end of a job attempt, success or failure. The worker stores the result
in a durable outbox **before** sending it and retries until it gets an
answer it can act on, across network outages and reboots. So the same result
**may arrive more than once**, and the orchestrator must treat finalize as
idempotent.

Request (`FinalizeRequest`), success:

```json
{
  "worker_id": "brothers-pc",
  "attempt_id": "holiday-2024#1",
  "status": "COMPLETED",
  "manifest_url": "/processed/holiday-2024/master.m3u8",
  "renditions": [
    {
      "resolution": "1080p",
      "playlist_url": "/processed/holiday-2024/1080p/index.m3u8",
      "width": 1920,
      "height": 1080,
      "bandwidth": 5128000,
      "encoder": "h264_nvenc"
    },
    {
      "resolution": "720p",
      "playlist_url": "/processed/holiday-2024/720p/index.m3u8",
      "width": 1280,
      "height": 720,
      "bandwidth": 2928000,
      "encoder": "h264_nvenc"
    }
  ],
  "metrics": {
    "total_time_ms": 412345,
    "transcode_time_ms": 398000,
    "publish_time_ms": 12100,
    "output_bytes": 1873205412
  }
}
```

Failure:

```json
{
  "worker_id": "brothers-pc",
  "status": "FAILED",
  "error_msg": "worker restarted while the job was running",
  "retryable": true,
  "metrics": { "total_time_ms": 81234 }
}
```

* `manifest_url` and every `playlist_url` are share-relative, with forward
  slashes and a leading slash.
* `bandwidth` is bits per second (video + audio), as written in the master
  playlist.
* `encoder` is the ffmpeg encoder actually used. `metrics.fallback_used` is
  true when a requested hardware encoder was replaced (unavailable at
  assignment, or it crashed and the job was redone in software).
* `retryable: true` marks failures caused by the environment (interrupted,
  NAS hiccup, worker shutting down, encoder crash). `false` (omitted) means
  the job itself is the problem (missing input, invalid spec) and another
  worker will not do better.

The response body is ignored (the fake orchestrator answers `{"ack": true}`).
Any 2xx acknowledges the result.

## Job specification

`assigned_job` is a `Job`:

```json
{
  "job_id": "holiday-2024",
  "attempt_id": "holiday-2024#1",
  "movie_id": "movie-456",
  "input": { "source_url": "raw/Holiday 2024.mkv", "format": "mkv" },
  "output_base": "processed/holiday-2024",
  "outputs": [
    { "resolution": "1080p", "bitrate": "5000k", "codec": "h264", "dest_path": "processed/holiday-2024/1080p" },
    { "resolution": "720p",  "bitrate": "2800k", "codec": "h264", "dest_path": "processed/holiday-2024/720p" },
    { "resolution": "360p",  "bitrate": "800k",  "codec": "h264", "dest_path": "processed/holiday-2024/360p",
      "audio_bitrate": "96k" }
  ],
  "hls_settings": { "master_playlist_name": "master.m3u8", "segment_time": 6, "segment_type": "mpegts" },
  "audio_config": { "codec": "aac", "bitrate": "128k", "channels": 2 }
}
```

| Field | Notes |
|---|---|
| `job_id` | Required. Must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` (it is used in file names). |
| `movie_id` | Optional, opaque to the worker. |
| `input.source_url` | Required. Share-relative path of the raw file. `input.format` is optional. |
| `output_base` | Directory of the master playlist. Default: the deepest common parent of all `dest_path`s. |
| `outputs[].resolution` | `2160p` / `4k`, `1440p`, `1080p`, `720p`, `480p`, `360p`, `240p`, or `source` (keep the source size). The worker never upscales. |
| `outputs[].bitrate` | Target video bitrate, e.g. `2500k` or `5M`. |
| `outputs[].codec` | A codec family (`h264`, `hevc`): the worker picks its best verified encoder, hardware first. Or a specific ffmpeg encoder (`h264_nvenc`, `libx264`): if the worker cannot use it, it substitutes the best encoder of the same family when fallback is enabled (the default). |
| `outputs[].dest_path` | Share-relative directory for this rendition's playlist and segments. Must be unique per output. |
| `outputs[].audio_codec`, `audio_bitrate` | Optional per-output overrides of `audio_config`. |
| `hls_settings` | Segmentation; every field optional (see defaults). |
| `audio_config.channels` | `2` downmixes to stereo (web friendly); `-1` keeps the source layout. |

Paths that escape the share (for example with `..`) are refused by the worker
and the job fails as non-retryable.

### Defaults

| Setting | Default |
|---|---|
| `hls_settings.segment_time` | `6` seconds (allowed 1-60) |
| `hls_settings.master_playlist_name` | `master.m3u8` |
| `hls_settings.segment_type` | `mpegts` (most compatible); or `fmp4` |
| `audio_config.codec` | `aac` |
| `audio_config.bitrate` | `128k` |
| `audio_config.channels` | `2` |
| rendition playlist name | `index.m3u8` in every `dest_path` (fixed) |

### Output layout on the share

For the job above:

```
<share>/
  raw/
    Holiday 2024.mkv
  processed/
    holiday-2024/
      master.m3u8          <- manifest_url, written last
      1080p/
        index.m3u8         <- playlist_url
        ...segments...
      720p/
        index.m3u8
        ...segments...
      360p/
        index.m3u8
        ...segments...
```

Segment file names are an implementation detail; follow the playlists. With
`segment_type: fmp4` each rendition also has an init segment.

Publishing is atomic per rendition: the worker copies a rendition to
`<dest_path>.staging-<job_id>.<worker_id>` on the share and then swaps it into
place with renames (the worker id in the name means two workers that briefly
hold the same job, after a lease expiry, never share a staging directory). The master playlist goes last, so once `master.m3u8` exists every
rendition it lists is complete. Ignore `*.staging-*` directories (a crash can
leave one behind; the worker cleans them up on its next start).

## Status codes

What the worker does with each answer:

| Endpoint | Status | Worker behaviour |
|---|---|---|
| sync | 404 | Re-registers, then syncs again. |
| progress (`PATCH /jobs/{id}`) | 409 or 410 | The job is no longer this worker's: abort it locally. |
| progress | 404 | Ignored (the orchestrator may have restarted); keep going. |
| finalize | 2xx | Result acknowledged; removed from the outbox. |
| finalize | 409, 410, 404, 400 | Permanently rejected; removed from the outbox (logged). |
| any | 5xx, 408, 429, network error | Retried with exponential backoff. |
| any | 401, 403 | Auth problem: logged loudly, retried slowly. |

## Worker status

| `status` | `status_reason` | Meaning |
|---|---|---|
| `IDLE` | (empty) | Ready for a job. |
| `BUSY` | `transcoding` | Running `current_job_id`. |
| `BUSY` | `system_busy` | Someone is using the PC (CPU/RAM above the worker's thresholds while idle). |
| `BUSY` | `nas_unavailable` | The worker cannot reach the NAS share. |
| `BUSY` | `ffmpeg_unavailable` | ffmpeg is missing or broken. |
| `BUSY` | `shutting_down` | Stopping; will go away soon. |

`status_reason` is informational. Scheduling only needs `status`.

## Orchestrator responsibilities

The worker is built to survive lost messages, crashes and restarts, but it
relies on the orchestrator for these:

1. **Reconcile on every sync.** If you believe worker W holds job J but W's
   sync reports a different or empty `current_job_id`, J was lost (for
   example the sync response that carried it was dropped, or W restarted).
   Requeue J.
2. **Leases.** If a worker holding a job stops syncing for a few intervals
   (3x the sync interval is a good default; the fake orchestrator uses 30 s),
   requeue the job. The PC was probably switched off.
3. **Assign only to `IDLE` workers**, and only in the response to that
   worker's sync.
4. **Idempotent finalize.** The same result can arrive several times: answer
   2xx again for a duplicate. Results from a worker that is no longer the
   job's assignee (its lease expired and the job moved on) get **409**.
   Stamp every assignment with a fresh `attempt_id` (e.g. `"<job_id>#<n>"`):
   the worker echoes it in progress and finalize requests (and in the
   "worker restarted" failure it sends after a crash), so a late result from
   an earlier attempt, even from the same worker, is recognisable exactly.
   Without it you have to guess from the payload.
5. **Retryable vs not.** Requeue `retryable: true` failures. Do not requeue
   `retryable: false` failures; mark the job failed.
6. **Cap retries.** Keep a per-job count of failed attempts and give up after
   a few (the fake orchestrator declares a job dead after 5 failures, or 20
   assignments whatever happened to them), so one poisoned file cannot keep
   every PC in the house busy forever.

### Delivery guarantees, from the worker's side

* **Finalize: at least once.** Results live in the worker's durable outbox
  until a 2xx (or a permanent rejection) comes back, even across reboots.
  Delivered oldest first.
* **Progress: best effort.** Dropped progress updates are not retried.
* **A crashed attempt is always reported.** On restart, a worker that finds
  its job-in-progress marker sends `FAILED` with `retryable: true`. If the
  job was already requeued by then, answer 409.

## mDNS discovery

Workers configured with `orchestrator_url: auto` (or
`transcode-worker init --orchestrator auto`) find the orchestrator with
mDNS / DNS-SD, so the same config works on every PC and the NAS may change
IP address. The orchestrator (or simply Avahi/Bonjour on the NAS) advertises:

| | |
|---|---|
| Service type | `_transcode-orch._tcp` |
| Domain | `local.` |
| Port | the orchestrator's HTTP port |
| TXT `path` | optional URL prefix, e.g. `path=/transcode` if the API is not at the root |
| TXT `scheme` | optional, `http` or `https` |

On a Linux NAS with Avahi, drop a file in `/etc/avahi/services/` (Avahi picks
it up automatically). A ready-made one is
[`deploy/avahi/transcode-orchestrator.service`](../deploy/avahi/transcode-orchestrator.service);
in short:

```xml
<?xml version="1.0" standalone='no'?>
<!DOCTYPE service-group SYSTEM "avahi-service.dtd">
<service-group>
  <name replace-wildcards="yes">transcode orchestrator on %h</name>
  <service>
    <type>_transcode-orch._tcp</type>
    <port>8080</port>
    <txt-record>scheme=http</txt-record>
  </service>
</service-group>
```

On a Mac (the advertisement lasts while the command runs):

```sh
dns-sd -R "transcode orchestrator" _transcode-orch._tcp local 8080 scheme=http
```

Check it from any machine with `avahi-browse -rt _transcode-orch._tcp` or
`dns-sd -B _transcode-orch._tcp`. If your NAS cannot advertise services, use
its IP address in `orchestrator_url` instead.

## Minimal orchestrator checklist

- [ ] `POST /api/v1/workers/register`: store the worker and its capabilities; answer 2xx (optionally with `sync_interval_sec`).
- [ ] `POST /api/v1/workers/sync`: answer 404 for unknown workers; record last-seen time; reconcile `current_job_id` against your assignment; assign a queued job only if `status` is `IDLE`.
- [ ] Lease sweeper: requeue jobs whose worker has not synced for about 3x the sync interval.
- [ ] `PATCH /api/v1/jobs/{id}`: store progress; answer 409 if the sender is not the assignee.
- [ ] `POST /api/v1/jobs/{id}/finalize`: idempotent; 409 for non-assignees; requeue retryable failures; mark non-retryable failures failed; record `manifest_url` on success.
- [ ] Retry cap per job.
- [ ] Persist the job queue if you want jobs to survive an orchestrator restart (workers re-register by themselves after a 404).
- [ ] Optional: require `Authorization: Bearer <token>` (workers send `auth_token`).
- [ ] Optional: advertise `_transcode-orch._tcp` over mDNS.
- [ ] Only point players at `manifest_url` after a `COMPLETED` finalize.

## The fake orchestrator

`cmd/fake-orchestrator` is an in-memory orchestrator for trying workers at
home before a real one exists, for demos, and for the e2e and chaos tests. It
implements every responsibility above and records anything a correct worker
must never do (for example a `COMPLETED` result whose output is incomplete on
the share) as a violation.

```sh
make fake-orchestrator NAS=/srv/media          # or: fake-orchestrator --addr :8080 --nas /srv/media
```

Useful flags: `--addr`, `--nas` (share root as seen by the orchestrator;
enables output verification), `--lease`, `--max-attempts`, `--token`,
`--sync-interval`. Run `fake-orchestrator --help` for the full list.

Admin API (no auth, for humans and tests):

| Endpoint | Purpose |
|---|---|
| `POST /admin/jobs` | Enqueue a `protocol.Job` (`job_id` optional); answers 201 `{"job_id": "..."}`. |
| `POST /admin/jobs/quick` | Enqueue from a source file: `{"source": "raw/a.mkv", "renditions": ["720p", "360p"]}`. |
| `GET /admin/state` | JSON snapshot of workers and jobs, with full history. |
| `GET /admin/summary` | Counts, violations and leftover files on the share. |
| `GET /admin/sources` | Video files found under `--nas`. |
| `POST /admin/restart` | Forget all registrations (simulates an orchestrator restart); `?lose_assignments=true` also drops assignments. |
| `GET/PUT/DELETE /admin/faults` | Inject errors, latency and dropped responses per endpoint. |
| `GET /` | A small auto-refreshing dashboard. |

Example:

```sh
curl -X POST localhost:8080/admin/jobs/quick -d '{"source": "raw/Holiday 2024.mkv"}'
```
