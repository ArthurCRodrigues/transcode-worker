<#
.SYNOPSIS
    Install or upgrade transcode-worker on Windows.

.DESCRIPTION
    Downloads the release for this PC (x64 or ARM64), verifies its SHA-256,
    installs it to "C:\Program Files\transcode-worker", adds that folder to the
    system PATH and checks for ffmpeg. With -Orchestrator and -NasPath (or by
    answering the questions) it also writes the config, installs the Windows
    service, sets the account the service logs on as, starts it and runs
    `transcode-worker check`.

    Safe to re-run: it stops the service, replaces the binary and starts it
    again, keeping your config.

    Run it from PowerShell opened with "Run as administrator".

    IMPORTANT, the classic Windows trap: services run as the SYSTEM account.
    SYSTEM cannot see mapped drives (Z:) and logs in to the NAS as the computer,
    not as you. Use the UNC path (\\NAS\share) and let the service log on as
    your Windows account; this script offers to do both.

.EXAMPLE
    irm https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.ps1 | iex

.EXAMPLE
    & ([scriptblock]::Create((irm https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.ps1))) -Orchestrator http://192.168.1.10:8080 -NasPath '\\NAS\media'

.EXAMPLE
    .\install.ps1 -Orchestrator auto -NasPath '\\NAS\media' -ServiceAccount '.\mom'
#>
[CmdletBinding()]
param(
    # Release tag to install, e.g. v2.0.0. Default: the latest release.
    [string]$Version = $env:VERSION,
    # Orchestrator URL, e.g. http://192.168.1.10:8080, or "auto" to find it on the LAN (mDNS).
    [string]$Orchestrator = $env:ORCHESTRATOR,
    # The NAS share as a UNC path, e.g. \\NAS\media (not a mapped drive letter).
    [string]$NasPath = $env:NAS_PATH,
    # Name shown on the orchestrator. Default: the computer name.
    [string]$WorkerId = $env:WORKER_ID,
    # Where to install. Default: C:\Program Files\transcode-worker.
    [string]$InstallDir = $env:INSTALL_DIR,
    # Windows account the service logs on as, e.g. .\mom. You will be asked for its password.
    [string]$ServiceAccount = $env:SERVICE_ACCOUNT,
    # Install and configure, but do not install or start the service.
    [switch]$NoService,
    # Never ask questions (for unattended installs).
    [switch]$NoPrompt,
    # Overwrite an existing config file.
    [switch]$Force
)

$ErrorActionPreference = 'Stop'
# The progress bar makes Invoke-WebRequest many times slower on PowerShell 5.1.
$ProgressPreference = 'SilentlyContinue'

$Repo = 'ArthurCRodrigues/transcode-worker'
$ServiceName = 'transcode-worker'
$ExeName = 'transcode-worker.exe'
$StateDir = "$env:ProgramData\transcode-worker"
$InvokedAsFile = [bool]$MyInvocation.MyCommand.Path

# ------------------------------------------------------------------ helpers --

function Write-Step([string]$Message) { Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Warn([string]$Message) { Write-Host "warning: $Message" -ForegroundColor Yellow }

function Test-Administrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Test-CanPrompt([bool]$Disabled) {
    if ($Disabled) { return $false }
    if (-not [Environment]::UserInteractive) { return $false }
    try { return -not [Console]::IsInputRedirected } catch { return $true }
}

function Read-YesNo([string]$Question, [bool]$Default = $true) {
    $hint = if ($Default) { '[Y/n]' } else { '[y/N]' }
    $answer = Read-Host "$Question $hint"
    if ([string]::IsNullOrWhiteSpace($answer)) { return $Default }
    return $answer -match '^[Yy]'
}

function Get-WorkerArch {
    # The machine-wide value is the real CPU even when this PowerShell runs emulated.
    $arch = (Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -Name PROCESSOR_ARCHITECTURE -ErrorAction SilentlyContinue).PROCESSOR_ARCHITECTURE
    if (-not $arch) { $arch = $env:PROCESSOR_ARCHITECTURE }
    switch ($arch) {
        'AMD64' { return 'amd64' }
        'ARM64' { return 'arm64' }
        default { throw "Unsupported Windows architecture '$arch': a 64-bit x64 or ARM64 PC is required." }
    }
}

function Resolve-ReleaseTag([string]$Requested) {
    if ($Requested) {
        if ($Requested -notmatch '^v') { $Requested = "v$Requested" }
        return $Requested
    }
    $headers = @{ 'User-Agent' = 'transcode-worker-installer'; 'Accept' = 'application/vnd.github+json' }
    if ($env:GITHUB_TOKEN) { $headers['Authorization'] = "Bearer $env:GITHUB_TOKEN" }
    try {
        $release = Invoke-RestMethod -UseBasicParsing -Headers $headers -Uri "https://api.github.com/repos/$Repo/releases/latest"
        if ($release.tag_name) { return [string]$release.tag_name }
    } catch {
        Write-Warn "GitHub API unavailable ($($_.Exception.Message)); trying the releases page."
    }
    # Fallback: /releases/latest redirects to /releases/tag/<tag>.
    try {
        $request = [System.Net.WebRequest]::Create("https://github.com/$Repo/releases/latest")
        $request.AllowAutoRedirect = $false
        $response = $request.GetResponse()
        $location = $response.Headers['Location']
        $response.Close()
        if ($location -match '/releases/tag/([^/]+)$') { return $Matches[1] }
    } catch {
        Write-Verbose "redirect lookup failed: $($_.Exception.Message)"
    }
    throw 'Could not determine the latest release. Pass -Version vX.Y.Z.'
}

function Add-MachinePath([string]$Dir) {
    $key = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
    # Read the raw value so entries like %SystemRoot% stay unexpanded.
    $raw = (Get-Item -Path $key).GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    $parts = @($raw -split ';' | Where-Object { $_ })
    if ($parts -notcontains $Dir) {
        Set-ItemProperty -Path $key -Name Path -Value (($parts + $Dir) -join ';') -Type ExpandString
        # Setting (and clearing) any variable through .NET broadcasts WM_SETTINGCHANGE,
        # so terminals opened from now on see the new PATH.
        [Environment]::SetEnvironmentVariable('TRANSCODE_WORKER_PATH_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('TRANSCODE_WORKER_PATH_REFRESH', $null, 'User')
        Write-Step "Added $Dir to the system PATH (new terminals will see it)"
    }
    if (($env:Path -split ';') -notcontains $Dir) { $env:Path = "$env:Path;$Dir" }
}

function Find-FFmpeg {
    # Pick up PATH changes made since this terminal opened (e.g. a fresh winget install).
    foreach ($scope in 'Machine', 'User') {
        foreach ($dir in ([Environment]::GetEnvironmentVariable('Path', $scope) -split ';')) {
            if ($dir -and (($env:Path -split ';') -notcontains $dir)) { $env:Path = "$env:Path;$dir" }
        }
    }
    $ffmpeg = Get-Command ffmpeg.exe -ErrorAction SilentlyContinue | Select-Object -First 1
    $ffprobe = Get-Command ffprobe.exe -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($ffmpeg -and $ffprobe) { return @{ FFmpeg = $ffmpeg.Source; FFprobe = $ffprobe.Source } }
    return $null
}

function Install-FFmpeg {
    if (-not (Get-Command winget.exe -ErrorAction SilentlyContinue)) {
        Write-Warn 'winget is not available. Install ffmpeg from https://www.gyan.dev/ffmpeg/builds/ and add its bin folder to PATH.'
        return
    }
    Write-Step 'Installing ffmpeg with winget (machine-wide)'
    & winget.exe install --id Gyan.FFmpeg --exact --scope machine --accept-source-agreements --accept-package-agreements
    if ($LASTEXITCODE -ne 0) {
        Write-Warn 'Machine-wide install failed; trying the default scope.'
        & winget.exe install --id Gyan.FFmpeg --exact --accept-source-agreements --accept-package-agreements
    }
}

# Mapped drives are per-user and invisible to services: translate Z:\x to \\NAS\share\x.
function Resolve-NasPath([string]$Path) {
    if ($Path -match '^([A-Za-z]):(.*)$') {
        $letter = $Matches[1].ToUpper()
        $rest = $Matches[2]
        $remote = (Get-ItemProperty -Path "HKCU:\Network\$letter" -Name RemotePath -ErrorAction SilentlyContinue).RemotePath
        if ($remote) {
            $unc = $remote.TrimEnd('\') + $rest
            Write-Warn "$($letter): is a mapped network drive, and Windows services cannot see mapped drives. Using its UNC path instead: $unc"
            $Path = $unc
        } else {
            Write-Warn "$Path is a drive letter. If it is a network drive, use its UNC path (\\NAS\share) instead: services cannot see mapped drives."
        }
    }
    if ($Path.StartsWith('\\')) { $Path = $Path.TrimEnd('\') }
    return $Path
}

function Get-AccountSid([string]$Account) {
    $name = $Account -replace '^\.\\', "$env:COMPUTERNAME\"
    $nt = New-Object System.Security.Principal.NTAccount($name)
    return $nt.Translate([System.Security.Principal.SecurityIdentifier]).Value
}

# "Log on as a service" is required for a service account. services.msc grants it
# automatically; sc.exe and the service APIs do not, so do it with secedit.
function Grant-ServiceLogonRight([string]$Sid) {
    $work = Join-Path ([IO.Path]::GetTempPath()) ('tw-secedit-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $work | Out-Null
    try {
        $exported = Join-Path $work 'export.inf'
        & secedit.exe /export /cfg $exported /areas USER_RIGHTS /quiet | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "secedit /export failed (exit code $LASTEXITCODE)" }
        $current = ''
        $line = Select-String -Path $exported -Pattern '^SeServiceLogonRight\s*=\s*(.*)$' | Select-Object -First 1
        if ($line) { $current = $line.Matches[0].Groups[1].Value.Trim() }
        if (@($current -split ',' | ForEach-Object { $_.Trim() }) -contains "*$Sid") { return }
        $value = if ($current) { "$current,*$Sid" } else { "*$Sid" }
        $template = Join-Path $work 'grant.inf'
        Set-Content -Path $template -Encoding Unicode -Value @(
            '[Unicode]', 'Unicode=yes',
            '[Version]', 'signature="$CHICAGO$"', 'Revision=1',
            '[Privilege Rights]', "SeServiceLogonRight = $value"
        )
        & secedit.exe /configure /db (Join-Path $work 'grant.sdb') /cfg $template /areas USER_RIGHTS /quiet | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "secedit /configure failed (exit code $LASTEXITCODE)" }
        Write-Step 'Granted "Log on as a service" to the account'
    } finally {
        Remove-Item -Recurse -Force -Path $work -ErrorAction SilentlyContinue
    }
}

function Register-ServiceLogon([pscredential]$Credential) {
    $account = $Credential.UserName
    $sid = Get-AccountSid $account
    Grant-ServiceLogonRight $sid
    # Win32_Service.Change keeps the password off any command line (unlike sc.exe).
    $service = Get-CimInstance -ClassName Win32_Service -Filter "Name='$ServiceName'"
    $result = Invoke-CimMethod -InputObject $service -MethodName Change -Arguments @{
        StartName     = $account
        StartPassword = $Credential.GetNetworkCredential().Password
    }
    if ($result.ReturnValue -ne 0) {
        throw "Could not set the service account to $account (Win32_Service.Change returned $($result.ReturnValue); 22 means the account name is wrong)."
    }
    # The worker keeps its state (and, as a service, its log) in ProgramData.
    New-Item -ItemType Directory -Force -Path $StateDir | Out-Null
    & icacls.exe $StateDir /grant "*$($sid):(OI)(CI)M" /T /Q | Out-Null
    if ($LASTEXITCODE -ne 0) { Write-Warn "Could not give $account write access to $StateDir (icacls exit code $LASTEXITCODE)." }
    Write-Step "The service will log on as $account"
}

# Services only see the PATH that existed when Windows booted, so a freshly
# installed ffmpeg is invisible to them until a reboot. Pin the full paths in
# the service's own environment instead (these override ffmpeg_path/ffprobe_path
# in config.yml; remove the "Environment" value under the service key to undo).
function Write-ServiceEnvironment([hashtable]$Vars) {
    $key = "HKLM:\SYSTEM\CurrentControlSet\Services\$ServiceName"
    if (-not (Test-Path $key)) { return }
    $existing = @((Get-ItemProperty -Path $key -Name Environment -ErrorAction SilentlyContinue).Environment)
    $keep = @($existing | Where-Object { $_ -and ($Vars.Keys -notcontains ($_ -split '=', 2)[0]) })
    $added = @($Vars.Keys | ForEach-Object { "$_=$($Vars[$_])" })
    New-ItemProperty -Path $key -Name Environment -PropertyType MultiString -Value ([string[]]($keep + $added)) -Force | Out-Null
}

# Runs the worker binary and returns its exit code. The output must go to the
# host: inside a function, a native command's stdout would otherwise become
# part of the return value (an array), and "(Invoke-Worker ...) -ne 0" on an
# array is truthy whenever the command printed anything.
function Invoke-Worker {
    & $script:Exe @args | Out-Host
    return $LASTEXITCODE
}

# --------------------------------------------------------------------- main --

function Install-TranscodeWorker {
    param(
        [string]$Version, [string]$Orchestrator, [string]$NasPath, [string]$WorkerId,
        [string]$InstallDir, [string]$ServiceAccount, [bool]$NoService, [bool]$NoPrompt, [bool]$Force
    )
    if ($PSVersionTable.PSVersion.Major -lt 5) { throw 'PowerShell 5.1 or newer is required.' }
    if ($PSVersionTable.PSEdition -eq 'Core' -and -not $IsWindows) { throw 'This installer is for Windows. On Linux and macOS use scripts/install.sh.' }
    if (-not $InstallDir) { $InstallDir = Join-Path $env:ProgramFiles 'transcode-worker' }
    if (-not (Test-Administrator)) {
        throw ('This installer needs administrator rights (it installs to Program Files and creates a Windows service). ' +
            'Right-click Start, choose "Terminal (Admin)" or "Windows PowerShell (Admin)", and run it again.')
    }
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $canPrompt = Test-CanPrompt $NoPrompt

    $arch = Get-WorkerArch
    $tag = Resolve-ReleaseTag $Version
    Write-Step "Installing transcode-worker $tag (windows/$arch)"

    $archive = "transcode-worker_$($tag -replace '^v', '')_windows_$arch.zip"
    # DOWNLOAD_URL replaces the GitHub release URL (mirrors, testing).
    $base = if ($env:DOWNLOAD_URL) { $env:DOWNLOAD_URL.TrimEnd('/') } else { "https://github.com/$Repo/releases/download/$tag" }
    $work = Join-Path ([IO.Path]::GetTempPath()) ('transcode-worker-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $work | Out-Null
    try {
        $zip = Join-Path $work $archive
        $sums = Join-Path $work 'checksums.txt'
        Write-Step "Downloading $archive"
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$archive" -OutFile $zip
        Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $sums

        $expected = $null
        foreach ($line in Get-Content -Path $sums) {
            $parts = $line -split '\s+', 2
            if ($parts.Count -eq 2 -and $parts[1].TrimStart('*') -eq $archive) { $expected = $parts[0].ToLowerInvariant() }
        }
        if (-not $expected) { throw "$archive is not listed in checksums.txt." }
        $actual = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash.ToLowerInvariant()
        if ($actual -ne $expected) { throw "Checksum mismatch for $archive (expected $expected, got $actual). The download is corrupt or was tampered with." }
        Write-Step 'Checksum OK'

        $extracted = Join-Path $work 'x'
        Expand-Archive -Path $zip -DestinationPath $extracted -Force
        Get-ChildItem -Path $extracted -Recurse -File | Unblock-File
        if (-not (Test-Path (Join-Path $extracted $ExeName))) { throw "$ExeName not found in $archive." }

        # Upgrade: Windows locks a running .exe, so stop the service first.
        $wasRunning = $false
        $service = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
        if ($service -and $service.Status -ne 'Stopped') {
            Write-Step 'Stopping the running service for the upgrade'
            Stop-Service -Name $ServiceName -Force
            $service.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(60))
            $wasRunning = $true
        }

        New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
        $script:Exe = Join-Path $InstallDir $ExeName
        for ($attempt = 1; $attempt -le 5; $attempt++) {
            try {
                Copy-Item -Path (Join-Path $extracted $ExeName) -Destination $script:Exe -Force
                break
            } catch {
                if ($attempt -eq 5) { throw "Could not replace $($script:Exe): $($_.Exception.Message). Is transcode-worker still running?" }
                Start-Sleep -Seconds 2
            }
        }
        foreach ($file in 'README.md', 'LICENSE', 'config-example.yml') {
            $src = Join-Path $extracted $file
            if (Test-Path $src) { Copy-Item -Path $src -Destination $InstallDir -Force }
        }
        Write-Step "Installed $($script:Exe)"
    } finally {
        Remove-Item -Recurse -Force -Path $work -ErrorAction SilentlyContinue
    }
    Add-MachinePath $InstallDir

    # ffmpeg
    $ff = Find-FFmpeg
    if (-not $ff) {
        Write-Warn 'ffmpeg/ffprobe not found. The worker needs both. Install them with:'
        Write-Host '    winget install --id Gyan.FFmpeg --exact --scope machine'
        if ($canPrompt -and (Read-YesNo 'Install ffmpeg now with winget?')) {
            Install-FFmpeg
            $ff = Find-FFmpeg
        }
    }
    if ($ff) { Write-Step "ffmpeg: $($ff.FFmpeg)" } else { Write-Warn 'Continuing without ffmpeg; the worker will report itself unavailable until it is installed.' }

    # Configuration
    $nas = $NasPath
    $orch = $Orchestrator
    if ((-not $nas -or -not $orch) -and $canPrompt) {
        Write-Host ''
        Write-Host 'Configure this worker now? (press Enter at the first question to skip)'
        if (-not $nas) { $nas = Read-Host '  NAS share as a UNC path, e.g. \\NAS\media' }
        if ($nas -and -not $orch) {
            $orch = Read-Host '  Orchestrator URL, e.g. http://192.168.1.10:8080 [auto = find it via mDNS]'
            if (-not $orch) { $orch = 'auto' }
        }
    }

    $configured = $false
    if ($nas -and $orch) {
        $nas = Resolve-NasPath $nas
        if (-not (Test-Path -LiteralPath $nas)) { Write-Warn "$nas is not reachable from this session right now. Continuing anyway." }
        $initArgs = @('init', '--orchestrator', $orch, '--nas', $nas)
        if ($WorkerId) { $initArgs += @('--worker-id', $WorkerId) }
        if ($Force) { $initArgs += '--force' }
        Write-Step "Writing the config (transcode-worker $($initArgs -join ' '))"
        if ((Invoke-Worker @initArgs) -ne 0) {
            if ($Force -or -not (Test-Path (Join-Path $StateDir 'config.yml'))) { throw 'init failed (see the message above).' }
            Write-Warn "Keeping the existing $StateDir\config.yml (use -Force to overwrite it)."
        }
        $configured = $true
    } elseif ($nas -or $orch) {
        Write-Warn 'Both -Orchestrator and -NasPath are needed to configure the worker; skipping configuration.'
    }

    # Service
    $startService = $wasRunning
    if ($configured -and -not $NoService) {
        if (-not (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue)) {
            Write-Step 'Installing the Windows service'
            if ((Invoke-Worker service install) -ne 0) { throw 'service install failed (see above).' }
        }
        $startService = $true

        $currentAccount = (Get-CimInstance -ClassName Win32_Service -Filter "Name='$ServiceName'").StartName
        $account = $ServiceAccount
        if (-not $account -and $currentAccount -eq 'LocalSystem' -and $canPrompt) {
            Write-Host ''
            Write-Host 'The service runs as the built-in SYSTEM account. SYSTEM cannot see mapped drives'
            Write-Host 'and logs in to the NAS as this computer rather than as you, so most NAS shares'
            Write-Host 'refuse it. Running the service as your Windows account fixes that.'
            if (Read-YesNo "Run the service as $env:USERNAME?") { $account = ".\$env:USERNAME" }
        }
        if ($account) {
            if ($account -notmatch '[\\@]') { $account = ".\$account" }
            if (-not $canPrompt) { throw "-ServiceAccount needs an interactive session to ask for the password of $account." }
            $credential = Get-Credential -UserName $account -Message "Windows password of $account (for a Microsoft account: the account password, not the PIN)"
            if (-not $credential) { throw 'No password given; the service account was not changed.' }
            Register-ServiceLogon $credential
        } elseif ($currentAccount -eq 'LocalSystem' -and $nas -like '\\*') {
            Write-Warn 'The service runs as SYSTEM. If it cannot reach the share, re-run with -ServiceAccount .\YourUser (or set it in services.msc > transcode-worker > Log On).'
        }

        if ($ff) {
            Write-ServiceEnvironment @{ WORKER_FFMPEG_PATH = $ff.FFmpeg; WORKER_FFPROBE_PATH = $ff.FFprobe }
        }
    }

    if ($startService -and (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue)) {
        Write-Step 'Starting the service'
        try {
            Start-Service -Name $ServiceName
        } catch {
            Write-Warn "The service did not start: $($_.Exception.Message)"
            Write-Warn 'Error 1069 means a wrong password for the service account. Check services.msc > transcode-worker > Log On.'
        }
    }

    Write-Host ''
    Write-Step 'Running: transcode-worker check'
    if ((Invoke-Worker check) -ne 0) { Write-Warn 'check reported problems (see above).' }
    Write-Host '(check runs as you; the service runs as its own account, so share access can differ.)'

    Write-Host ''
    if ($configured) {
        Write-Step "Done. transcode-worker $tag is installed."
        Write-Host "    status: transcode-worker service status"
        Write-Host "    logs:   $StateDir\logs\transcode-worker.log"
        Write-Host '    tip:    set this PC to never sleep while plugged in, or jobs will stall:'
        Write-Host '            Settings > System > Power > Screen and sleep'
    } else {
        Write-Step "transcode-worker $tag is installed. To finish setting up this worker, in an admin terminal:"
        Write-Host '    transcode-worker init --orchestrator http://<nas-ip>:8080 --nas \\NAS\media'
        Write-Host '    transcode-worker service install'
        Write-Host '    transcode-worker service start'
        Write-Host '    transcode-worker check'
        Write-Host '    (or re-run this installer with -Orchestrator and -NasPath)'
    }
}

try {
    Install-TranscodeWorker -Version $Version -Orchestrator $Orchestrator -NasPath $NasPath -WorkerId $WorkerId `
        -InstallDir $InstallDir -ServiceAccount $ServiceAccount -NoService $NoService.IsPresent `
        -NoPrompt $NoPrompt.IsPresent -Force $Force.IsPresent
    # Don't leak the exit code of the last native command (e.g. a failed check).
    if ($InvokedAsFile) { exit 0 }
} catch {
    Write-Host ''
    Write-Host "error: $($_.Exception.Message)" -ForegroundColor Red
    # Only set an exit code when run as a file: under `irm | iex`, exit would close the window.
    if ($InvokedAsFile) { exit 1 }
}
