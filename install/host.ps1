# Lattice Host installer (APL-923)
#
# Installs lattice-host, the read-only Lattice agent for a Windows Server /
# Hyper-V host, enrols it with a single-use join token and starts its service.
#
#   $env:LATTICE_JOIN_TOKEN = '<token from Lattice → Servers → Add server>'
#   irm https://lattice-api.appleby.cloud/install/host | iex
#
# Run in an elevated PowerShell (Administrator). Settings, all optional except
# the token, are read from the environment:
#
#   LATTICE_JOIN_TOKEN    single-use join token (required, valid 30 minutes)
#   LATTICE_API_URL       API base URL (default https://lattice-api.appleby.cloud)
#   LATTICE_HOST_VERSION  release tag to install, e.g. v0.3.1 (default: latest)
#
# The binary comes from the lattice-host GitHub release and is verified against
# the release's .sha256 file before anything runs. GitHub's API is never
# called (no rate limit): /releases/latest/download/<asset> redirects to the
# newest release's asset.

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$Repo       = 'aidenappl/lattice-host'
$Asset      = 'lattice-host_windows_amd64.exe'
$InstallDir = Join-Path $env:ProgramFiles 'Lattice Host'
$ExePath    = Join-Path $InstallDir 'lattice-host.exe'

function Fail([string]$msg) {
    Write-Host "error: $msg" -ForegroundColor Red
    exit 1
}

function Step([string]$msg) { Write-Host "==> $msg" -ForegroundColor Cyan }

# ---- preflight ----

$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Fail 'run this from an elevated PowerShell (Run as Administrator)'
}
if (-not [Environment]::Is64BitOperatingSystem) {
    Fail 'lattice-host needs 64-bit Windows'
}

$Token = $env:LATTICE_JOIN_TOKEN
if ([string]::IsNullOrWhiteSpace($Token)) {
    Fail 'set $env:LATTICE_JOIN_TOKEN to a join token from Lattice (Servers → Add server) first'
}
$Api = $env:LATTICE_API_URL
if ([string]::IsNullOrWhiteSpace($Api)) { $Api = 'https://lattice-api.appleby.cloud' }
$Api = $Api.TrimEnd('/')
if ($Api -notmatch '^https?://') { Fail "LATTICE_API_URL must start with http:// or https:// (got '$Api')" }

$Version = $env:LATTICE_HOST_VERSION
if ([string]::IsNullOrWhiteSpace($Version)) {
    $Base = "https://github.com/$Repo/releases/latest/download"
    $Label = 'latest'
} else {
    if ($Version -notmatch '^v\d+\.\d+\.\d+$') { Fail "LATTICE_HOST_VERSION must look like v1.2.3 (got '$Version')" }
    $Base = "https://github.com/$Repo/releases/download/$Version"
    $Label = $Version
}

# ---- download and verify ----

$Tmp = Join-Path ([IO.Path]::GetTempPath()) ("lattice-host-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $Tmp | Out-Null
try {
    $TmpExe = Join-Path $Tmp $Asset
    $TmpSum = "$TmpExe.sha256"

    Step "Downloading lattice-host ($Label)"
    try {
        Invoke-WebRequest -UseBasicParsing -Uri "$Base/$Asset" -OutFile $TmpExe
        Invoke-WebRequest -UseBasicParsing -Uri "$Base/$Asset.sha256" -OutFile $TmpSum
    } catch {
        Fail "download failed from $Base : $($_.Exception.Message)"
    }

    # The .sha256 file is "<hex>  lattice-host_windows_amd64.exe".
    $Expected = ((Get-Content -Raw $TmpSum).Trim() -split '\s+')[0].ToLowerInvariant()
    if ($Expected -notmatch '^[0-9a-f]{64}$') { Fail 'the release checksum file is malformed' }
    $Actual = (Get-FileHash -Algorithm SHA256 -Path $TmpExe).Hash.ToLowerInvariant()
    if ($Actual -ne $Expected) {
        Fail "checksum mismatch: expected $Expected, got $Actual. Nothing was installed."
    }
    Step 'Checksum verified'

    # ---- install ----

    # The service is registered as LatticeHost (lattice-host service.Name).
    $Existing = Get-Service -Name 'LatticeHost' -ErrorAction SilentlyContinue
    if ($Existing -and $Existing.Status -ne 'Stopped') {
        Step 'Stopping the existing LatticeHost service'
        & $ExePath service stop | Out-Host
        if ($LASTEXITCODE -ne 0) { Stop-Service -Name 'LatticeHost' -Force }
    }
    # The SCM reports Stopped before the process has exited and released the
    # exe (Waterfall: 'file in use' 2 s after the stop). Wait for it, then
    # kill anything left so the copy below can replace the file.
    Get-Process -Name 'lattice-host' -ErrorAction SilentlyContinue | Wait-Process -Timeout 30 -ErrorAction SilentlyContinue
    Get-Process -Name 'lattice-host' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 500

    Step "Installing to $InstallDir"
    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    Copy-Item -Force -Path $TmpExe -Destination $ExePath
} finally {
    Remove-Item -Recurse -Force -Path $Tmp -ErrorAction SilentlyContinue
}

# ---- enrol and start ----

Step "Joining $Api"
& $ExePath join --api $Api --token $Token
if ($LASTEXITCODE -ne 0) {
    Fail 'join failed (the token may be used or expired: create a new one in Lattice and run this again)'
}

# A domain controller (DomainRole 4 backup, 5 primary) has no local groups,
# and AD refuses NT SERVICE\LatticeHost in its builtin groups (error 87), so
# the virtual account could not read Hyper-V. On a DC the agent runs as
# LocalSystem instead; member servers and standalone hosts are unchanged.
$IsDomainController = (Get-CimInstance Win32_ComputerSystem).DomainRole -ge 4

Step 'Installing the service'
# lattice-host 'service install' refuses an existing service, so a re-run
# keeps the registered one (same exe path) and only fixes what is below.
$ServiceExists = [bool](Get-Service -Name 'LatticeHost' -ErrorAction SilentlyContinue)
if ($IsDomainController) {
    Write-Host 'warning: domain controller: the agent runs as LocalSystem, since DCs have no local groups for a virtual account' -ForegroundColor Yellow
    if (-not $ServiceExists) {
        & $ExePath service install --no-start --account LocalSystem
        if ($LASTEXITCODE -ne 0) { Fail 'service install failed' }
    }
    $startName = (Get-CimInstance Win32_Service -Filter "Name='LatticeHost'").StartName
    if ($startName -ne 'LocalSystem') {
        & sc.exe config LatticeHost obj= LocalSystem | Out-Null
        if ($LASTEXITCODE -ne 0) { Fail 'could not set the LatticeHost service to run as LocalSystem' }
    }
} elseif (-not $ServiceExists) {
    & $ExePath service install --no-start
    if ($LASTEXITCODE -ne 0) { Fail 'service install failed' }
}

# Restart on failure (10 s, 30 s, 60 s; the count resets daily), also after a
# non-crash exit. The agent's self-update (host_update, APL-1024) exits after
# swapping its exe and relies on these to start the new one; lattice-host
# 'service install' sets the same, and older installs or a re-run get them
# here.
& sc.exe failure LatticeHost reset= 86400 actions= restart/10000/restart/30000/restart/60000 | Out-Null
if ($LASTEXITCODE -ne 0) { Fail 'could not set the LatticeHost recovery actions' }
& sc.exe failureflag LatticeHost 1 | Out-Null
if ($LASTEXITCODE -ne 0) { Fail 'could not enable recovery on non-crash failures' }

# The service runs as the virtual account NT SERVICE\LatticeHost, which only
# exists once the service does. It reads Hyper-V, performance counters and
# event logs, so it joins those local groups. Groups are found by well-known
# SID so a localised Windows works too.
$ServiceAccount = 'NT SERVICE\LatticeHost'
$Groups = @(
    @{ Sid = 'S-1-5-32-578'; Name = 'Hyper-V Administrators' },
    @{ Sid = 'S-1-5-32-558'; Name = 'Performance Monitor Users' },
    @{ Sid = 'S-1-5-32-573'; Name = 'Event Log Readers' }
)
if ($IsDomainController) {
    # LocalSystem already reads Hyper-V, counters and event logs.
    $Groups = @()
} else {
    Step "Granting $ServiceAccount read access (local groups)"
}
foreach ($g in $Groups) {
    $group = Get-LocalGroup -SID $g.Sid -ErrorAction SilentlyContinue
    if (-not $group) {
        Write-Host "warning: local group '$($g.Name)' not found (is Hyper-V installed?)" -ForegroundColor Yellow
        continue
    }
    try {
        Add-LocalGroupMember -SID $g.Sid -Member $ServiceAccount -ErrorAction Stop
    } catch [Microsoft.PowerShell.Commands.MemberExistsException] {
        # already a member: re-running the installer is fine
    } catch {
        Fail "could not add $ServiceAccount to '$($group.Name)': $($_.Exception.Message)"
    }
}

# host_update (APL-1024) downloads the new exe beside the running one and
# swaps them, so the service account needs modify on the install dir.
# SYSTEM and Administrators keep full control (granted explicitly too);
# inheritance from Program Files stays. On a DC the service is SYSTEM.
if (-not $IsDomainController) {
    Step "Granting $ServiceAccount modify on $InstallDir (agent self-update)"
    & icacls.exe $InstallDir /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' "${ServiceAccount}:(OI)(CI)M" /Q | Out-Null
    if ($LASTEXITCODE -ne 0) { Fail "could not grant $ServiceAccount modify on $InstallDir" }
}

# join wrote host.yaml and host-token.bin (DPAPI, machine scope) here.
# SYSTEM and Administrators get full control, the service account modify,
# nobody else anything.
$DataDir = Join-Path $env:ProgramData 'Lattice'
Step "Restricting $DataDir"
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
# The ACL goes on the directory only: /inheritance:r with /T stripped the
# files join already wrote (host.yaml, host-token.bin) down to an empty DACL,
# so the service could not read its config and exited 1. The files then
# reset to inherit the directory's ACL.
# On a DC the service is SYSTEM, which the first grant covers.
$Grants = @('*S-1-5-18:(OI)(CI)F', '*S-1-5-32-544:(OI)(CI)F')
if (-not $IsDomainController) { $Grants += "${ServiceAccount}:(OI)(CI)M" }
& icacls.exe $DataDir /inheritance:r /grant:r @Grants /Q | Out-Null
if ($LASTEXITCODE -ne 0) { Fail "could not set the ACL on $DataDir" }
if (Get-ChildItem -LiteralPath $DataDir -Force) {
    & icacls.exe "$DataDir\*" /reset /T /Q | Out-Null
    if ($LASTEXITCODE -ne 0) { Fail "could not reset the ACLs of the files in $DataDir" }
}

# The SYSTEM maintenance helper (APL-931, lattice-host v0.0.15+). The agent
# is not an administrator, so Windows Update, slmgr and shutdown (patch and
# rearm runs) go through the LatticeHostMaint scheduled task, which runs a
# protected copy of this exe (C:\Program Files\Lattice Host Maint) as SYSTEM.
# 'service install' registers it on a fresh install; on a re-run the service
# already exists and 'service install-helper' registers or repairs it. It runs
# here in both cases, after the reset above: that reset leaves the request
# directory ($DataDir\maint) inheriting the service account's modify, and the
# helper refuses every request until install-helper restores its ACL. Not on a
# DC (LocalSystem is already elevated). A failure is a warning: the agent still
# runs, and Lattice shows maint_helper missing and blocks patch and rearm runs.
if (-not $IsDomainController) {
    Step 'Installing the SYSTEM maintenance helper'
    & $ExePath service install-helper
    if ($LASTEXITCODE -ne 0) {
        Write-Host "warning: the maintenance helper could not be installed: patch and rearm runs stay blocked (maint_helper missing) until '$ExePath service install-helper' succeeds as an administrator" -ForegroundColor Yellow
    }
}

Step 'Starting the service'
& $ExePath service start
if ($LASTEXITCODE -ne 0) { Fail 'service start failed (see the Application event log, source lattice-host)' }
# service start returns once the SCM accepted it; a service that cannot read
# its config exits a moment later. Check it is still running.
Start-Sleep -Seconds 5
$svc = Get-Service -Name 'LatticeHost' -ErrorAction SilentlyContinue
if (-not $svc -or $svc.Status -ne 'Running') {
    $state = if ($svc) { $svc.Status } else { 'missing' }
    Fail "the LatticeHost service is not running ($state): see the Application event log (source lattice-host) and $DataDir\logs\lattice-host.log"
}

Remove-Item Env:\LATTICE_JOIN_TOKEN -ErrorAction SilentlyContinue
Write-Host ''
Write-Host 'lattice-host is installed and running. It appears in Lattice under Servers within a minute.' -ForegroundColor Green
