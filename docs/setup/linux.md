# Linux and Raspberry Pi

This guide covers any systemd-based distribution (Debian, Ubuntu, Raspberry Pi
OS, Fedora, Arch, openSUSE...). The worker is one static binary; the only
runtime dependency is ffmpeg.

Order matters a little: **mount the share and install ffmpeg first**, then
install the worker, so `transcode-worker check` can confirm everything at the
end.

## 1. Mount the NAS share

The worker reads raw videos from and writes HLS output to the share, so it
must be mounted at a fixed path *before* the service starts. Use `/etc/fstab`,
not a desktop file manager (GNOME/KDE mounts live in your login session and
vanish for services).

```sh
sudo mkdir -p /mnt/nas
```

**NFS** (Synology, TrueNAS, Unraid, or any Linux NAS):

```
# /etc/fstab
nas.local:/volume1/media  /mnt/nas  nfs  _netdev,nofail,x-systemd.automount,soft,timeo=150,retrans=3  0  0
```

**SMB / CIFS** (Windows shares, most consumer NAS boxes). Install `cifs-utils`
first, and keep the password in a root-only file:

```
# /etc/fstab  (one line)
//nas.local/media  /mnt/nas  cifs  _netdev,nofail,x-systemd.automount,credentials=/etc/nas-credentials,uid=transcode-worker,gid=transcode-worker,file_mode=0664,dir_mode=0775,iocharset=utf8  0  0
```

```sh
sudo install -m 600 /dev/null /etc/nas-credentials
sudoedit /etc/nas-credentials      # username=... and password=... lines
```

What the options do:

- `uid=` / `gid=` decide who owns the files on an SMB mount. Use
  `transcode-worker` if you install the package (install it first, so the user
  exists). For the script install the service runs as root, which can write
  regardless, so `uid=` can be your own user.
- `_netdev` waits for the network; `nofail` lets the PC boot even when the NAS
  is off.
- `x-systemd.automount` mounts on first access and remounts after the NAS
  comes back.
- `soft` (NFS) makes reads fail instead of hanging forever if the NAS dies.
  The worker also has its own `stall_timeout`.

Then `sudo mount -a` (or `sudo systemctl daemon-reload && ls /mnt/nas`) and
check you can see your files.

### NAS permissions: who writes the files?

The service account must be able to **read and write** the share:

| How you installed | Service runs as |
|---|---|
| `install.sh` or `transcode-worker service install` | `root` |
| `.deb` / `.rpm` / `.apk` package | `transcode-worker` (a system user the package creates) |

- **NFS and root**: most NFS servers *squash* root to `nobody`, so a root
  service cannot write. Either map root to an admin user on the NAS (Synology:
  *Squash: Map root to admin*), or use the package and give the
  `transcode-worker` user's UID write access on the NAS.
- **SMB**: the NAS sees whoever is in the credentials file; locally,
  ownership comes from the `uid=` / `gid=` mount options, so match them to the
  service user.

`transcode-worker check` tests real read and write access on the share.

## 2. Install ffmpeg

| Distribution | Command |
|---|---|
| Debian, Ubuntu, Raspberry Pi OS | `sudo apt install ffmpeg` |
| Fedora | enable [RPM Fusion](https://rpmfusion.org/Configuration), then `sudo dnf install ffmpeg --allowerasing` (Fedora's own `ffmpeg-free` lacks libx264) |
| Arch | `sudo pacman -S ffmpeg` |
| openSUSE | `sudo zypper install ffmpeg` (Packman repository for full codecs) |
| Alpine | `sudo apk add ffmpeg` |

## 3. Install the worker

### Option A: install script (any distribution)

```sh
curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh \
  | sh -s -- --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
```

It detects the architecture, downloads the release, verifies its SHA-256,
installs `/usr/local/bin/transcode-worker`, writes
`/etc/transcode-worker/config.yml`, installs and starts the systemd service and
runs `transcode-worker check`. Without arguments it only installs the binary
(and asks the two questions if you run it in a terminal). Run it again at any
time to upgrade. `sh -s -- --help` lists the options.

Use `--orchestrator auto` if the orchestrator advertises itself with mDNS (see
[docs/protocol.md](../protocol.md#mdns-discovery)).

### Option B: package (Debian, Ubuntu, Raspberry Pi OS, Fedora)

Download the package for your architecture from the
[releases page](https://github.com/ArthurCRodrigues/transcode-worker/releases)
(`amd64`/`x86_64` for PCs, `arm64`/`aarch64` for 64-bit Raspberry Pi OS,
`armhf` for 32-bit Raspberry Pi OS), then:

```sh
sudo apt install ./transcode-worker_*_arm64.deb        # or: sudo dnf install ./transcode-worker-*.rpm
sudoedit /etc/transcode-worker/config.yml              # set orchestrator_url and nas_mount_path
sudo -u transcode-worker transcode-worker check --config /etc/transcode-worker/config.yml
sudo systemctl enable --now transcode-worker
```

The package ships a hardened unit
([deploy/systemd/transcode-worker.service](../../deploy/systemd/transcode-worker.service))
that runs as the `transcode-worker` user. That user is a member of the
`video` and `render` groups for GPU encoders, has state in
`/var/lib/transcode-worker` and scratch space in `/var/cache/transcode-worker`.
Customize it with `sudo systemctl edit transcode-worker`, for example to run as
your own user:

```ini
[Service]
User=alice
Group=alice
```

Packages are not signed yet: `dnf` prints a warning and plain `rpm -i` needs
`--nosignature`.

### Option C: by hand

```sh
tar -xzf transcode-worker_*_linux_arm64.tar.gz
sudo install -m 755 transcode-worker /usr/local/bin/
sudo transcode-worker init --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
sudo transcode-worker service install
sudo transcode-worker service start
sudo transcode-worker check
```

Run `init` with `sudo` too: as root it writes the system-wide
`/etc/transcode-worker/config.yml` that the service uses. Without sudo it
writes a per-user config in `~/.config/transcode-worker/`, which the root
service will not find.

`transcode-worker service install --user` installs a per-user systemd service
instead (no root needed). It only runs while you are logged in unless you
enable lingering: `sudo loginctl enable-linger $USER`.

## 4. Check and watch it

```sh
sudo transcode-worker check                # config, ffmpeg, encoders, NAS read/write, disk, orchestrator
transcode-worker probe                     # which encoders really work on this machine
transcode-worker service status
journalctl -u transcode-worker -f          # logs
```

## Scratch space and /tmp

By default scratch files go to `/tmp/transcode-worker`. On Fedora, Arch,
Debian 13 and others, `/tmp` is a RAM disk (tmpfs) that is far too small for
a movie's worth of HLS segments. If `df -h /tmp` shows `tmpfs`, point
`temp_dir` at a real disk:

```yaml
temp_dir: "/var/tmp/transcode-worker"
```

The packaged unit already uses `/var/cache/transcode-worker`. On a Raspberry Pi,
prefer a USB SSD over the SD card: transcoding writes a lot, and SD cards wear
out.

## Hardware encoding

The worker test-encodes every hardware encoder at startup and only uses the
ones that work, so a missing driver costs you speed, not correctness.
`transcode-worker probe` shows the result.

- **Intel and AMD (VAAPI, Quick Sync):** install the VA driver
  (`intel-media-va-driver` or `mesa-va-drivers` on Debian/Ubuntu). The service
  user needs access to `/dev/dri/renderD128` (group `render`, sometimes
  `video`). The package adds its user to both. For a root service there is
  nothing to do.
- **NVIDIA (NVENC):** the proprietary driver plus an ffmpeg built with NVENC
  (the distribution ffmpeg on Ubuntu, Debian and RPM Fusion is).
- Restrict or disable hardware encoding with `hwaccel: none` or
  `hwaccel: "vaapi"`.

## Raspberry Pi notes

- **Use the 64-bit Raspberry Pi OS** on a Pi 3, 4 or 5. Software encoding
  (libx264) is noticeably faster on 64-bit, and you get the `arm64` build.
  32-bit Raspberry Pi OS works with the `armv7` (Pi 2/3/4) or `armv6` (Pi 1,
  Zero) build. `install.sh` picks the right one.
- **Hardware H.264 (`h264_v4l2m2m`):** available on the Pi 3 and 4 through the
  V4L2 memory-to-memory interface, with caveats. It tops out at 1080p, has
  coarse rate control (bitrates are approximate) and is fussy about odd frame
  sizes. Quality per bit is clearly below libx264. The worker verifies it with
  a test encode and falls back to software if it fails mid-job. If you prefer
  consistent quality over speed, set `hwaccel: none`.
- **The Pi 5 has no hardware video encoder.** It encodes in software only
  (the fastest Pi at that, but expect well below real time for 1080p).
- The service user needs the `video` group for `/dev/video*`. The package
  handles it; for a root service there is nothing to do.
- Keep it cool: a Pi without a heatsink throttles within minutes of a long
  encode. Consider `priority: idle` and `max_threads: 3` if it also runs other
  things.
- Prefer wired Ethernet: every job reads the whole source and writes all
  renditions over the network.

## Upgrade and uninstall

- **Script install:** run the install command again. It replaces the binary
  and restarts the service if it was running.
- **Package:** install the newer package. Your `/etc/transcode-worker/config.yml`
  is kept.
- **Uninstall (script):** `sudo transcode-worker service stop`,
  `sudo transcode-worker service uninstall`,
  `sudo rm /usr/local/bin/transcode-worker`. Optionally remove
  `/etc/transcode-worker` and `/var/lib/transcode-worker`.
- **Uninstall (package):** `sudo apt remove transcode-worker` (or `dnf remove`).

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| status `BUSY` / `nas_unavailable` | share not mounted, or the service user cannot read/write it (see [NAS permissions](#nas-permissions-who-writes-the-files)) |
| status `BUSY` / `ffmpeg_unavailable` | ffmpeg missing, or not on the service's PATH: set `ffmpeg_path: /full/path/ffmpeg` |
| status `BUSY` / `system_busy` | someone is using the PC; tune `busy_cpu_percent` / `busy_ram_percent` |
| `permission denied` on `/dev/dri/renderD128` | service user not in the `render` group |
| jobs fail with "no space left" | `/tmp` is tmpfs; set `temp_dir` (see above) |
| worker never registers | wrong `orchestrator_url`, or the orchestrator is down: `curl http://NAS:8080/` from this PC |
