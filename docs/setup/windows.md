# Windows

Windows 10 or 11, 64-bit (x64 or ARM64). The worker runs as a Windows service,
starts at boot (delayed, so the network is up first) and restarts itself if it
crashes.

## The one thing to get right: how the service reaches the NAS

Windows services run as the built-in **SYSTEM** account by default, and SYSTEM:

1. **cannot see mapped drives.** `Z:` exists only in your login session. Use
   the UNC path instead: `\\NAS\media` (or `\\192.168.1.10\media`).
2. **logs in to the NAS as the computer** (`WORKGROUP\MOMS-PC$`), not as you.
   Most NAS boxes refuse that, unless the share allows guest access.

The fix is to let the service **log on as a real Windows account**, usually
the person's own. The installer offers to do it. To do it by hand, see
[Service account](#service-account) below.

## 1. Install ffmpeg

In a terminal:

```powershell
winget install --id Gyan.FFmpeg --exact --scope machine
```

Open a **new** terminal and check with `ffmpeg -version`. Without winget,
download a build from https://www.gyan.dev/ffmpeg/builds/, unzip it to
`C:\ffmpeg` and add `C:\ffmpeg\bin` to the system PATH.

## 2. Install the worker

Open PowerShell **as administrator**: right-click Start, then *Terminal
(Admin)* or *Windows PowerShell (Admin)*. Then run:

```powershell
irm https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.ps1 | iex
```

It asks where the share is and where the orchestrator is, then:

- downloads the release for this PC and verifies its SHA-256;
- installs `C:\Program Files\transcode-worker\transcode-worker.exe` and adds
  that folder to the system PATH;
- checks for ffmpeg (and offers to install it with winget);
- turns a mapped drive like `Z:\movies` into its UNC path automatically;
- writes `C:\ProgramData\transcode-worker\config.yml`;
- installs the `transcode-worker` service and offers to run it as your
  account (asks for your password once);
- starts the service and runs `transcode-worker check`.

To skip the questions, pass the answers:

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.ps1))) `
    -Orchestrator http://192.168.1.10:8080 -NasPath '\\NAS\media' -ServiceAccount ".\$env:USERNAME"
```

Other options: `-Version v2.0.0`, `-WorkerId moms-pc`, `-NoService`, `-Force`
(overwrite the config), `-NoPrompt`. Run the same command again to upgrade:
it stops the service, replaces the binary and starts it again, keeping the
config.

### By hand

Download `transcode-worker_<version>_windows_amd64.zip` (or `_arm64`) from the
[releases page](https://github.com/ArthurCRodrigues/transcode-worker/releases),
unzip it somewhere permanent (e.g. `C:\Program Files\transcode-worker`), and in
an admin terminal:

```powershell
cd 'C:\Program Files\transcode-worker'
.\transcode-worker.exe init --orchestrator http://192.168.1.10:8080 --nas '\\NAS\media'
.\transcode-worker.exe service install
.\transcode-worker.exe service start
.\transcode-worker.exe check
```

## Service account

### Easiest: the Services app

1. Press Win+R, type `services.msc`, press Enter.
2. Double-click **Transcode Worker**, open the **Log On** tab.
3. Choose **This account**, enter `.\yourname` and your Windows password.
4. Click OK (Windows grants the "Log on as a service" right for you), then
   right-click the service and choose **Restart**.

### From the command line

```powershell
sc.exe config transcode-worker obj= ".\yourname" password= "your-password"
```

(The space after `obj=` and `password=` is required.) Unlike the Services app,
`sc.exe` does **not** grant the "Log on as a service" right, so the service
then fails with error 1069 until you grant it. Windows Home has no
`secpol.msc` to do that, so prefer the installer (`-ServiceAccount .\yourname`,
which grants the right) or the Services app.
`transcode-worker service install --username .\yourname --password ...` sets
the account at install time, with the same caveat.

Notes:

- **Microsoft accounts** (you sign in with an email address): the account name
  is the short local name (run `whoami` and use the part after the backslash,
  as `.\thatname`), and the password is your **Microsoft account password, not
  your PIN**.
- **NAS login differs from the Windows login?** Save the NAS credentials for
  that Windows account (in a normal, non-admin terminal, logged in as that
  user): `cmdkey /add:NAS /user:NAS\nasuser /pass`. The service uses them
  when it runs as that account.
- If the service account is not an administrator, it needs write access to
  `C:\ProgramData\transcode-worker`. The installer grants it.

## Where things are

| What | Where |
|---|---|
| Program | `C:\Program Files\transcode-worker\transcode-worker.exe` |
| Config | `C:\ProgramData\transcode-worker\config.yml` |
| State (pending results, job marker) | `C:\ProgramData\transcode-worker\` |
| Service log | `C:\ProgramData\transcode-worker\logs\transcode-worker.log` (rotated) |
| Service | `transcode-worker` ("Transcode Worker" in services.msc) |

Paths in `config.yml` go in **single quotes** (`'\\NAS\media'`): inside double
quotes a backslash starts an escape sequence.

## Firewall

Nothing to open. The worker only makes outbound connections (to the
orchestrator and the NAS). If `orchestrator_url: auto` cannot find the
orchestrator, the firewall or the network may be dropping mDNS multicast; use
the IP address instead (`http://192.168.1.10:8080`).

## Sleep and power

A sleeping PC drops its job. The orchestrator gives the job to another worker
after a few missed heartbeats, but the work is lost. On PCs that should
transcode overnight:

- Settings > System > Power > Screen and sleep: *When plugged in, put my
  device to sleep after*: **Never** (turning the screen off is fine).
- Or from an admin terminal: `powercfg /change standby-timeout-ac 0`.

## Hardware encoding

The gyan.dev ffmpeg builds include NVIDIA (NVENC), Intel (Quick Sync) and AMD
(AMF) encoders. The worker test-encodes each one at startup and uses only
those that work; `transcode-worker probe` shows the result. Keep GPU drivers
up to date. Note that `probe` and `check` run as *you*, while the service runs
as its own account.

## Windows Security (Defender)

Real-time scanning of every segment the worker writes slows transcoding down.
You can exclude the scratch folder (Windows Security > Virus & threat
protection > Manage settings > Exclusions). Occasionally Defender flags new Go
programs as suspicious; the release checksums let you verify the file is the
one published.

## Uninstall

In an admin terminal:

```powershell
transcode-worker service stop
transcode-worker service uninstall
Remove-Item -Recurse 'C:\Program Files\transcode-worker'
Remove-Item -Recurse 'C:\ProgramData\transcode-worker'   # config, state and logs
```

Then remove `C:\Program Files\transcode-worker` from the system PATH (Settings
> System > About > Advanced system settings > Environment Variables).

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| service does not start, error 1069 | wrong password for the service account, or the account lacks "Log on as a service" (use the Services app to set it) |
| status `BUSY` / `nas_unavailable` | the service is SYSTEM (see the top of this page), or `nas_mount_path` is a drive letter |
| `check` passes but the service says `nas_unavailable` | `check` ran as you; the service runs as another account |
| status `BUSY` / `ffmpeg_unavailable` | services only see the PATH from when Windows booted. Reboot once, or set `ffmpeg_path` / `ffprobe_path` to full paths. The installer pins them in the service's environment (registry value `Environment` under `HKLM\SYSTEM\CurrentControlSet\Services\transcode-worker`) |
| nothing in the log | check the Windows Event Viewer > Windows Logs > Application |
