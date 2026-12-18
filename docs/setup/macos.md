# macOS

macOS 12 or newer, Intel or Apple Silicon. The worker runs under launchd and
uses VideoToolbox, Apple's hardware encoder, when it passes the startup test
encode.

## 1. Install ffmpeg

With [Homebrew](https://brew.sh):

```sh
brew install ffmpeg
```

Homebrew puts it in `/opt/homebrew/bin` (Apple Silicon) or `/usr/local/bin`
(Intel). Remember that path for later: launchd services do not inherit your
shell's PATH.

## 2. Decide how the worker reaches the NAS

On macOS this choice decides how you install the service.

**A share you mount in Finder** (Go > Connect to Server, `smb://nas.local/media`,
mounted at `/Volumes/media`) belongs to *your login session*. A system service
(LaunchDaemon, running as root) cannot use it. You have two options:

| | Runs when | Share mounted with | Install as |
|---|---|---|---|
| **A. Per-user service** (simplest) | you are logged in | Finder, reconnected at login | `transcode-worker service install --user` (no sudo) |
| **B. System service** | from boot, nobody logged in | autofs (below) | `sudo transcode-worker service install` |

For a Mac that is mostly used by someone during the day and left on at night,
logged in, **A** is fine. For a headless Mac mini, use **B**.

### Option A: Finder mount, reconnected at login

1. Finder > Go > Connect to Server > `smb://nas.local/media`, tick
   *Remember this password in my keychain*.
2. System Settings > General > Login Items > add the mounted share, so it
   reconnects after every login.

### Option B: autofs mount for the system service

autofs mounts the share for the whole system, on first access, and remounts
it if the NAS reboots. As root:

```sh
# 1. Map file with the share (the password is stored in this file, so keep it root-only).
sudo tee /etc/auto_nas >/dev/null <<'EOF'
/System/Volumes/Data/nas  -fstype=smbfs,soft,noowners,nosuid,rw  ://nasuser:nas-password@nas.local/media
EOF
sudo chmod 600 /etc/auto_nas

# 2. Register it in /etc/auto_master (one line, appended once).
echo '/-  auto_nas  -nosuid' | sudo tee -a /etc/auto_master

# 3. Reload autofs and test.
sudo automount -cv
ls /System/Volumes/Data/nas
```

For NFS, the map line is
`/System/Volumes/Data/nas  -fstype=nfs,resvport,soft,rw  nas.local:/volume1/media`.
Use `/System/Volumes/Data/nas` as `nas_mount_path` (or add `nas` to
`/etc/synthetic.conf` to get a `/nas` shortcut after a reboot). macOS updates
sometimes reset `/etc/auto_master`; if the share disappears after an update,
add the line again.

## 3. Install the worker

The install script downloads the right build (it detects Apple Silicon even
from a Rosetta terminal), verifies its SHA-256 and installs
`/usr/local/bin/transcode-worker`:

**Option B (system service)**: one line installs, configures and starts it:

```sh
curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh \
  | sh -s -- --orchestrator http://192.168.1.10:8080 --nas /System/Volumes/Data/nas
```

It writes `/usr/local/etc/transcode-worker/config.yml` and pins the full
Homebrew paths of ffmpeg and ffprobe in it, because launchd starts services
with a minimal PATH.

**Option A (per-user service)**: install the binary, then configure it as
yourself:

```sh
curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh | sh -s -- --no-prompt
transcode-worker init --orchestrator http://192.168.1.10:8080 --nas /Volumes/media
```

Then edit `~/Library/Application Support/transcode-worker/config.yml` and set
the full ffmpeg paths (from `which ffmpeg ffprobe`):

```yaml
ffmpeg_path: '/opt/homebrew/bin/ffmpeg'
ffprobe_path: '/opt/homebrew/bin/ffprobe'
```

and install the service:

```sh
transcode-worker service install --user
transcode-worker service start
transcode-worker check
```

### Manual launchd job

If you prefer to manage launchd yourself, a commented plist with low-priority
settings (`ProcessType Background`, `LowPriorityIO`, `Nice 10`) and Homebrew
on the PATH is in
[deploy/launchd/](../../deploy/launchd/io.github.arthurcrodrigues.transcode-worker.plist).
Use it *instead of* `service install`, not in addition.

## 4. Check and watch it

```sh
sudo transcode-worker check          # or without sudo for the per-user service
transcode-worker probe               # which encoders work (VideoToolbox, x264...)
sudo transcode-worker service status
```

The logs of the system service are in `/usr/local/var/log/transcode-worker.out.log`
and `.err.log`. If they are not there, `plutil -p
/Library/LaunchDaemons/transcode-worker.plist` shows where launchd writes them.

## Privacy prompts and permissions

- **Network volumes:** if `check` reports *operation not permitted* on the
  share while Finder can open it, macOS privacy protection is blocking the
  binary. In System Settings > Privacy & Security > Full Disk Access, click
  `+`, press Cmd+Shift+G, type `/usr/local/bin/transcode-worker` and enable it.
  Then restart the service.
- **Local network (macOS 15 and newer):** apps need permission to talk to
  devices on the LAN. If a per-user service logs *no route to host* for the
  orchestrator, allow it under Privacy & Security > Local Network, or use the
  system service (option B).

## VideoToolbox

`h264_videotoolbox` and `hevc_videotoolbox` are fast and gentle on the
battery, especially on Apple Silicon. At the same bitrate they look a little
worse than x264. The worker uses them when the job asks for a codec family
(`h264`, `hevc`) and they pass the test encode. To force software encoding,
set `hwaccel: none`.

## Sleep

A sleeping Mac drops its job (the orchestrator reassigns it after a few missed
heartbeats). On a Mac that should transcode overnight:

- System Settings > Displays > Advanced (or Energy / Battery > Options):
  **Prevent automatic sleeping when the display is off** (on power adapter).
- Or: `sudo pmset -c sleep 0` (never sleep on AC power).

## Uninstall

```sh
sudo transcode-worker service stop
sudo transcode-worker service uninstall     # without sudo and with --user for option A
sudo rm /usr/local/bin/transcode-worker
sudo rm -rf /usr/local/etc/transcode-worker "/Library/Application Support/transcode-worker"
```

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| status `BUSY` / `ffmpeg_unavailable` | launchd does not see Homebrew's PATH: set `ffmpeg_path` / `ffprobe_path` to full paths |
| status `BUSY` / `nas_unavailable` | system service with a Finder-mounted share (use autofs or the per-user service), or the privacy block above |
| per-user service stops when you log out | expected; use the system service for a headless Mac |
| worker never registers | wrong `orchestrator_url`, or Local Network permission (macOS 15+) |
