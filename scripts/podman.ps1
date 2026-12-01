#!/usr/bin/env pwsh
#Requires -Version 5.1
<#
.SYNOPSIS
    Run ARTEX on Podman for Windows, sharing the podman machine's network with
    Windows so 9router (or any other service on 127.0.0.1) is reachable unchanged.

.DESCRIPTION
    Podman on Windows runs containers inside a WSL-backed "podman machine" VM.
    With WSL mirrored networking (.wslconfig: networkingMode=mirrored) that VM
    shares Windows' interfaces AND its loopback, so:

        container --host net--> VM 127.0.0.1 --mirrored--> Windows 127.0.0.1

    That means a container started with --network=host reaches 9router at
    http://127.0.0.1:20128/v1 exactly as .env already configures it, and uses the
    machine's real connection (Wi-Fi, WARP, VPN) instead of a separate NAT
    network with its own internet path. Nothing is written to the Wi-Fi adapter:
    no static IP, no DNS server, no route. The only prerequisite is the WSL
    setting, which this script checks and reports.

    Two consequences of mirrored networking drive the flags below:
      * A listener bound to 127.0.0.1 inside the VM is NOT visible to Windows,
        so ARTEX and its recording proxy bind 0.0.0.0 inside the VM. Windows
        reaches them on 127.0.0.1; inbound from the LAN is still refused by the
        Windows/Hyper-V firewall default (see -LanLockdown to make that explicit).
      * Host bind mounts from /mnt/d are world-writable and ignore chmod, which
        trips ARTEX's fail-closed agent-isolation self-test, so runtime state
        lives in Podman named volumes inside the VM (like
        docker-compose.desktop.yml does for Docker Desktop).

.PARAMETER Action
    up       Build if needed, start PostgreSQL and ARTEX, wait until healthy.
    down     Stop and remove both containers (volumes are kept).
    restart  Recreate both containers from the current image.
    status   Show machine, containers, volumes and listeners.
    check    Verify networking, 9router reachability, UI and isolation.
    logs     Show ARTEX logs (add -Follow to stream).
    build    Build artex:local from this checkout.

.PARAMETER Build
    Force an image rebuild before starting (up).

.PARAMETER Recreate
    Remove and recreate the containers even if they already exist (up).

.PARAMETER Purge
    With down, also delete the named volumes (data, keys, skills, pgdata).

.PARAMETER KeepMachine
    With down, leave the podman machine (the WSL VM) running instead of stopping
    it. By default down stops it so Windows gets the memory back.

.PARAMETER ShowCommands
    Echo every podman command before it runs.

.PARAMETER LanLockdown
    With up, add Windows Firewall inbound block rules for 8787/8788 so the
    mirrored listeners cannot be reached from the LAN. Needs an elevated shell.

.PARAMETER Follow
    With logs, stream instead of printing the last 200 lines.

.EXAMPLE
    .\scripts\podman.ps1 up

.EXAMPLE
    .\scripts\podman.ps1 check
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)]
    [ValidateSet('up', 'down', 'restart', 'status', 'check', 'logs', 'build')]
    [string]$Action = 'up',

    [switch]$Build,
    [switch]$Recreate,
    [switch]$Purge,
    [switch]$LanLockdown,
    [switch]$Follow,
    [switch]$ShowCommands,
    [switch]$KeepMachine,

    [int]$TimeoutSeconds = 300
)

# Native commands (podman, netsh) report through exit codes and stderr. Windows
# PowerShell turns redirected stderr into a terminating error under 'Stop', so the
# script keeps cmdlet errors non-terminating and fails explicitly instead.
$ErrorActionPreference = 'Continue'

$RepoRoot     = Split-Path -Parent $PSScriptRoot
$Image        = 'artex:local'
$PgImage      = 'docker.io/library/postgres:16-alpine'
$PgContainer  = 'artex-postgres'
$AppContainer = 'artex'
$PgVolume     = 'artex-pgdata'
$DataVolume   = 'artex-data'
$KeysVolume   = 'artex-keys'
$SkillsVolume = 'artex-skills'
$AllVolumes   = @($PgVolume, $DataVolume, $KeysVolume, $SkillsVolume)
$UiUrl        = 'http://127.0.0.1:8787/'
$ProxyAddr    = '127.0.0.1:8788'
$DefaultLlm   = 'http://127.0.0.1:20128/v1/models'

function Write-Step([string]$Message) { Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Ok([string]$Message)   { Write-Host "  ok  $Message" -ForegroundColor Green }
function Write-Note([string]$Message) { Write-Host "  ..  $Message" -ForegroundColor DarkGray }
function Write-Warn([string]$Message) { Write-Host "  !   $Message" -ForegroundColor Yellow }
function Write-Fail([string]$Message) { Write-Host "  x   $Message" -ForegroundColor Red }

# With -ShowCommands every podman invocation is echoed before it runs, so the
# output shows the engine doing the work instead of just its results. The
# function shadows podman.exe inside this script, which covers every call site
# (including the bare `& podman ...` ones).
$script:ShowCommands = [bool]$ShowCommands
$script:PodmanExe = (Get-Command podman.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
if (-not $script:PodmanExe) { $script:PodmanExe = 'podman' }

function podman {
    if ($script:ShowCommands) {
        Write-Host ("  $ podman " + ($args -join ' ')) -ForegroundColor DarkCyan
    }
    & $script:PodmanExe @args
}

function Invoke-Podman {
    param([string[]]$Arguments, [switch]$AllowFailure)
    $out = & podman @Arguments 2>&1
    $code = $LASTEXITCODE
    if ($code -ne 0 -and -not $AllowFailure) {
        throw "podman $($Arguments -join ' ') failed (exit $code):`n$($out -join "`n")"
    }
    return @{ Output = @($out); Code = $code }
}

function Test-ContainerExists([string]$Name) {
    & podman container exists $Name 2>$null
    return ($LASTEXITCODE -eq 0)
}

function Test-ContainerRunning([string]$Name) {
    if (-not (Test-ContainerExists $Name)) { return $false }
    $state = (& podman inspect --format '{{.State.Running}}' $Name 2>$null)
    return ($state -eq 'true')
}

function Get-MachineState {
    $state = (& podman machine inspect --format '{{.State}}' 2>$null)
    if ($LASTEXITCODE -ne 0) { return 'missing' }
    return ($state | Select-Object -First 1)
}

function Ensure-Machine {
    $state = Get-MachineState
    if ($state -eq 'missing') {
        throw "No podman machine exists. Create one with: podman machine init"
    }
    if ($state -ne 'running') {
        Write-Step "Starting podman machine ($state)"
        & podman machine start
        if ($LASTEXITCODE -ne 0) { throw 'podman machine start failed' }
    }
    Write-Ok "podman machine is running"
}

function Stop-MachineIfIdle {
    # The VM is what costs memory. Stop it once ARTEX was the last thing using
    # it, so Windows gets the RAM back; anything else still running in the
    # machine keeps it up.
    $running = @(& podman ps --format '{{.Names}}' 2>$null) | Where-Object { $_ }
    if ($running.Count -gt 0) {
        Write-Note "podman machine left running: other containers are up ($($running -join ', '))"
        return
    }
    Write-Step 'Stopping the podman machine to release memory'
    & podman machine stop
    if ($LASTEXITCODE -eq 0) { Write-Ok 'podman machine stopped' }
    else { Write-Warn 'podman machine stop failed; run: podman machine stop' }
}

function Read-DotEnv([string]$Path) {
    $map = [ordered]@{}
    if (-not (Test-Path -LiteralPath $Path)) { return $map }
    foreach ($raw in Get-Content -LiteralPath $Path) {
        $line = $raw.Trim().TrimStart([char]0xFEFF)
        if ($line -eq '' -or $line.StartsWith('#')) { continue }
        $idx = $line.IndexOf('=')
        if ($idx -lt 1) { continue }
        $key = $line.Substring(0, $idx).Trim()
        $val = $line.Substring($idx + 1).Trim()
        if ($val.Length -ge 2) {
            $first = $val.Substring(0, 1)
            if (($first -eq '"' -or $first -eq "'") -and $val.EndsWith($first)) {
                $val = $val.Substring(1, $val.Length - 2)
            }
        }
        $map[$key] = $val
    }
    return $map
}

# Writes a LF-only env file. Podman's --env-file parser does not strip CRLF, so a
# Windows .env passed directly would put a trailing \r in every value.
function New-EnvFile([System.Collections.Specialized.OrderedDictionary]$Map, [string]$Name) {
    $path = Join-Path ([System.IO.Path]::GetTempPath()) "artex-podman-$Name-$PID.env"
    $sb = New-Object System.Text.StringBuilder
    foreach ($key in $Map.Keys) {
        if ($key -notmatch '^[A-Za-z_][A-Za-z0-9_]*$') { continue }
        $value = [string]$Map[$key]
        [void]$sb.Append($key).Append('=').Append($value).Append("`n")
    }
    [System.IO.File]::WriteAllText($path, $sb.ToString(), (New-Object System.Text.UTF8Encoding $false))
    return $path
}

function Get-AppEnv {
    $envMap = Read-DotEnv (Join-Path $RepoRoot '.env')
    if (-not $envMap.Contains('POSTGRES_PASSWORD') -or [string]::IsNullOrWhiteSpace($envMap['POSTGRES_PASSWORD'])) {
        throw "POSTGRES_PASSWORD is not set in $RepoRoot\.env (copy .env.example to .env and set it)"
    }
    $user = if ($envMap.Contains('POSTGRES_USER') -and $envMap['POSTGRES_USER']) { $envMap['POSTGRES_USER'] } else { 'artex' }
    $db   = if ($envMap.Contains('POSTGRES_DB')   -and $envMap['POSTGRES_DB'])   { $envMap['POSTGRES_DB'] }   else { 'artex' }

    # Same mapping docker-compose.yml applies. The DSN host is the podman
    # machine's loopback, which mirrored networking shares with Windows.
    $app = [ordered]@{}
    foreach ($key in $envMap.Keys) { $app[$key] = $envMap[$key] }
    $app['ARTEX_PG_HOST']     = '127.0.0.1'
    $app['ARTEX_PG_PORT']     = '5432'
    $app['ARTEX_PG_USER']     = $user
    $app['ARTEX_PG_PASSWORD'] = $envMap['POSTGRES_PASSWORD']
    $app['ARTEX_PG_DBNAME']   = $db
    $app['ARTEX_PG_SSLMODE']  = 'disable'
    $app['ARTEX_JWT_KEY_DIR'] = '/app/keys'
    $app['ARTEX_SKILL_DIR']   = '/app/skills'
    return $app
}

function Get-PgEnv {
    $envMap = Read-DotEnv (Join-Path $RepoRoot '.env')
    if (-not $envMap.Contains('POSTGRES_PASSWORD') -or [string]::IsNullOrWhiteSpace($envMap['POSTGRES_PASSWORD'])) {
        throw "POSTGRES_PASSWORD is not set in $RepoRoot\.env"
    }
    $pg = [ordered]@{}
    $pg['POSTGRES_USER']              = if ($envMap.Contains('POSTGRES_USER') -and $envMap['POSTGRES_USER']) { $envMap['POSTGRES_USER'] } else { 'artex' }
    $pg['POSTGRES_PASSWORD']          = $envMap['POSTGRES_PASSWORD']
    $pg['POSTGRES_DB']                = if ($envMap.Contains('POSTGRES_DB') -and $envMap['POSTGRES_DB']) { $envMap['POSTGRES_DB'] } else { 'artex' }
    $pg['POSTGRES_HOST_AUTH_METHOD']  = 'scram-sha-256'
    return $pg
}

function Ensure-Volumes {
    foreach ($vol in $AllVolumes) {
        & podman volume exists $vol 2>$null
        if ($LASTEXITCODE -ne 0) {
            Invoke-Podman @('volume', 'create', $vol) | Out-Null
            Write-Ok "created volume $vol"
        }
    }
}

function Build-Image([switch]$Force) {
    & podman image exists $Image 2>$null
    $exists = ($LASTEXITCODE -eq 0)
    if ($exists -and -not $Force) {
        Write-Ok "image $Image already present (use -Build to rebuild)"
        return
    }
    Write-Step "Building $Image (first build downloads toolchains; can take 10-20 min)"
    # Build steps reach GitHub/npm/Go proxies. The podman bridge was timing out
    # against some CDNs from this host, so build in the machine's host netns too.
    & podman build --network=host --build-arg ARTEX_VERSION=dev -t $Image $RepoRoot
    if ($LASTEXITCODE -ne 0) { throw 'image build failed' }
    Write-Ok "built $Image"
}

function Start-Postgres {
    $pg = Get-PgEnv
    $envFile = New-EnvFile $pg 'pg'
    try {
        $hba = Join-Path $RepoRoot 'docker\wsl\pg-hba-scram.sh'
        $args = @(
            'run', '-d', '--name', $PgContainer, '--network=host',
            '--security-opt', 'no-new-privileges',
            '--env-file', $envFile,
            '--health-cmd', "pg_isready -U $($pg['POSTGRES_USER']) -d $($pg['POSTGRES_DB'])",
            '--health-interval', '5s', '--health-timeout', '3s', '--health-retries', '30',
            '-v', "${PgVolume}:/var/lib/postgresql/data",
            '-v', "${hba}:/docker-entrypoint-initdb.d/zz-pg-hba-scram.sh:ro",
            $PgImage, 'postgres', '-c', 'listen_addresses=127.0.0.1'
        )
        Invoke-Podman $args | Out-Null
    }
    finally {
        Remove-Item -LiteralPath $envFile -ErrorAction SilentlyContinue
    }
    Write-Ok "started $PgContainer on 127.0.0.1:5432"
}

function Wait-Postgres {
    Write-Step 'Waiting for PostgreSQL'
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        $status = (& podman inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' $PgContainer 2>$null)
        switch ($status) {
            'healthy' { Write-Ok 'PostgreSQL is healthy'; return }
            'unhealthy' {
                & podman logs --tail 40 $PgContainer
                throw 'PostgreSQL reported unhealthy'
            }
        }
        if (-not (Test-ContainerRunning $PgContainer)) {
            & podman logs --tail 60 $PgContainer
            throw 'PostgreSQL container exited'
        }
        Start-Sleep -Seconds 2
    }
    throw "PostgreSQL did not become healthy within $TimeoutSeconds seconds"
}

function Start-Artex {
    $app = Get-AppEnv
    $envFile = New-EnvFile $app 'app'
    try {
        $args = @(
            'run', '-d', '--name', $AppContainer, '--network=host',
            '--security-opt', 'no-new-privileges:true',
            '--env-file', $envFile,
            '-v', "${DataVolume}:/app/data",
            '-v', "${KeysVolume}:/app/keys",
            '-v', "${SkillsVolume}:/app/skills",
            $Image, '-addr', '0.0.0.0:8787', '-proxy', '0.0.0.0:8788'
        )
        Invoke-Podman $args | Out-Null
    }
    finally {
        Remove-Item -LiteralPath $envFile -ErrorAction SilentlyContinue
    }
    Write-Ok "started $AppContainer (UI 0.0.0.0:8787, proxy 0.0.0.0:8788 inside the VM)"
}

function Wait-Artex {
    Write-Step 'Waiting for ARTEX'
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (-not (Test-ContainerRunning $AppContainer)) {
            & podman logs --tail 80 $AppContainer
            throw 'ARTEX container exited during startup'
        }
        try {
            $resp = Invoke-WebRequest -Uri $UiUrl -UseBasicParsing -TimeoutSec 3 -MaximumRedirection 0 -ErrorAction Stop
            Write-Ok "ARTEX answers on $UiUrl (HTTP $($resp.StatusCode))"
            return
        }
        catch {
            $code = $null
            if ($_.Exception.Response -and $_.Exception.Response.StatusCode) {
                $code = [int]$_.Exception.Response.StatusCode
            }
            if ($code -and $code -ge 200 -and $code -lt 500) {
                Write-Ok "ARTEX answers on $UiUrl (HTTP $code)"
                return
            }
        }
        Start-Sleep -Seconds 2
    }
    & podman logs --tail 80 $AppContainer
    throw "ARTEX did not answer on $UiUrl within $TimeoutSeconds seconds"
}

function Show-SetupToken {
    if (-not (Test-ContainerExists $AppContainer)) { return }
    # The token is on stderr, like the rest of the server log.
    $logs = (& podman logs $AppContainer 2>&1)
    $hit = $logs | Select-String -Pattern 'Setup token for the /setup page:\s*(\S+)' | Select-Object -Last 1
    if ($hit) {
        Write-Host "  Setup token: $($hit.Matches[0].Groups[1].Value)" -ForegroundColor Magenta
        return
    }
    $note = $logs | Select-String -Pattern 'setup token' | Select-Object -Last 1
    if ($note) { Write-Host "  $($note.Line.Trim())" -ForegroundColor DarkGray }
}

function Show-Summary {
    Write-Host ''
    Write-Host '  ARTEX is up' -ForegroundColor Green
    Write-Host "  UI:     $UiUrl"
    Write-Host "  Proxy:  http://$ProxyAddr  (browser extension / agent HTTP_PROXY)"
    Write-Host "  Data:   podman volume $DataVolume ($KeysVolume, $SkillsVolume, $PgVolume)"
    Write-Host ''
    Write-Host "  Stop:   .\scripts\podman.ps1 down"
    Write-Host "  Check:  .\scripts\podman.ps1 check"
    Show-SetupToken
}

function Get-WslMirrored {
    $path = Join-Path $env:USERPROFILE '.wslconfig'
    if (-not (Test-Path -LiteralPath $path)) { return $false }
    $text = Get-Content -LiteralPath $path -Raw
    return ($text -match '(?im)^\s*networkingMode\s*=\s*mirrored\s*$')
}

function Get-LlmProbeUrl {
    $envMap = Read-DotEnv (Join-Path $RepoRoot '.env')
    $base = $envMap['ARTEX_LLM_BASE_URL']
    if ([string]::IsNullOrWhiteSpace($base)) { return $DefaultLlm }
    return ($base.TrimEnd('/') + '/models')
}

function Test-LlmFromMachine([string]$Url) {
    $code = (& podman machine ssh "curl -s -o /dev/null -w '%{http_code}' --max-time 6 '$Url'" 2>$null)
    return (($code | Select-Object -Last 1) -eq '200')
}

function Test-LlmFromContainer([string]$Url) {
    if (-not (Test-ContainerRunning $AppContainer)) { return $false }
    $py = "import urllib.request,sys;print(urllib.request.urlopen('$Url',timeout=6).status)"
    $out = (& podman exec $AppContainer python3 -c $py 2>$null)
    return (($out | Select-Object -Last 1) -eq '200')
}

function Test-UiFromWindows {
    try {
        $r = Invoke-WebRequest -Uri $UiUrl -UseBasicParsing -TimeoutSec 5 -MaximumRedirection 0 -ErrorAction Stop
        return $true
    }
    catch {
        if ($_.Exception.Response -and $_.Exception.Response.StatusCode) { return $true }
        return $false
    }
}

function Get-IsolationLine {
    if (-not (Test-ContainerExists $AppContainer)) { return $null }
    # ARTEX logs to stderr; podman keeps the two streams apart, so merge them.
    $hit = (& podman logs $AppContainer 2>&1) | Select-String -Pattern '\[isolation\]' | Select-Object -Last 1
    if ($hit) { return $hit.Line.Trim() }
    return $null
}

function Test-AdapterUntouched {
    $route = Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
        Sort-Object RouteMetric | Select-Object -First 1
    if (-not $route) { return @{ Ok = $false; Detail = 'no default route' } }
    $ip = Get-NetIPInterface -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4
    $addr = Get-NetIPAddress -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue |
        Where-Object { $_.IPAddress -notlike '169.254.*' } | Select-Object -First 1
    $dns = Get-DnsClientServerAddress -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue
    # The check is that the script did not turn this into a static-IP adapter.
    # DNS servers are reported as-is, together with the process that actually
    # answers on them: a VPN or WARP client legitimately points the adapter at
    # its own local proxy, and that is not something this script changes.
    $dhcp = ($ip.Dhcp -eq 'Enabled')
    $origin = if ($addr) { $addr.PrefixOrigin } else { 'unknown' }
    $servers = @($dns.ServerAddresses | Where-Object { $_ })
    $dnsText = if ($servers.Count -gt 0) { $servers -join ',' } else { 'automatic' }
    $owner = $null
    foreach ($server in $servers) {
        $endpoint = Get-NetUDPEndpoint -LocalAddress $server -LocalPort 53 -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($endpoint) {
            $owner = (Get-Process -Id $endpoint.OwningProcess -ErrorAction SilentlyContinue).ProcessName
            if ($owner) { break }
        }
    }
    $dnsNote = if ($owner) { "served by $owner, not set by this script" } else { 'from the OS, not set by this script' }
    $ipText = if ($addr) { $addr.IPAddress } else { 'none' }
    $detail = "$($ip.InterfaceAlias): DHCP=$($ip.Dhcp), IP=$ipText ($origin), DNS=$dnsText ($dnsNote)"
    return @{ Ok = ($dhcp -and $origin -eq 'Dhcp'); Detail = $detail }
}

function New-CheckResult([string]$Name, [bool]$Ok, [string]$Detail) {
    return [pscustomobject]@{
        Check  = $Name
        Result = $(if ($Ok) { 'PASS' } else { 'FAIL' })
        Detail = $Detail
    }
}

function Invoke-Check {
    $results = @()

    $state = Get-MachineState
    $results += New-CheckResult 'podman machine' ($state -eq 'running') "state=$state"

    $mirrored = Get-WslMirrored
    $mirrorDetail = if ($mirrored) {
        '.wslconfig networkingMode=mirrored'
    }
    else {
        'add networkingMode=mirrored under [wsl2] in %USERPROFILE%\.wslconfig, then wsl --shutdown'
    }
    $results += New-CheckResult 'WSL mirrored networking' $mirrored $mirrorDetail

    $adapter = Test-AdapterUntouched
    $results += New-CheckResult 'adapter left on DHCP' $adapter.Ok $adapter.Detail

    $llm = Get-LlmProbeUrl
    $vmOk = Test-LlmFromMachine $llm
    $results += New-CheckResult '9router from podman machine' $vmOk $llm

    $ctrOk = Test-LlmFromContainer $llm
    $results += New-CheckResult '9router from ARTEX container' $ctrOk "$llm (host network)"

    $pgOk = Test-ContainerRunning $PgContainer
    $results += New-CheckResult 'PostgreSQL container' $pgOk $PgContainer

    $appOk = Test-ContainerRunning $AppContainer
    $results += New-CheckResult 'ARTEX container' $appOk $AppContainer

    $uiOk = Test-UiFromWindows
    $results += New-CheckResult 'UI from Windows' $uiOk $UiUrl

    $iso = Get-IsolationLine
    $isoOk = ($iso -and $iso -match 'self-test passed')
    $isoDetail = if ($iso) { $iso } else { 'no [isolation] log line yet' }
    $results += New-CheckResult 'agent isolation self-test' $isoOk $isoDetail

    $results | Format-Table -AutoSize -Wrap | Out-String | Write-Host

    $failed = @($results | Where-Object { $_.Result -eq 'FAIL' }).Count
    if ($failed -gt 0) {
        Write-Fail "$failed check(s) failed"
        $script:ExitCode = 1
        return
    }
    Write-Ok 'all checks passed'
    $script:ExitCode = 0
}

function Invoke-Up {
    Ensure-Machine
    if (-not (Get-WslMirrored)) {
        Write-Warn 'WSL is not in mirrored networking mode; 127.0.0.1 will not be shared with Windows.'
        Write-Warn 'Add this to %USERPROFILE%\.wslconfig under [wsl2], then run: wsl --shutdown'
        Write-Warn '    networkingMode=mirrored'
    }
    Build-Image -Force:$Build

    $appExists = Test-ContainerExists $AppContainer
    $pgExists = Test-ContainerExists $PgContainer
    if ($Recreate -or ($appExists -and $Build)) {
        Write-Step 'Recreating containers'
        if ($appExists) { Invoke-Podman @('rm', '-f', $AppContainer) | Out-Null }
        if ($pgExists) { Invoke-Podman @('rm', '-f', $PgContainer) | Out-Null }
        $appExists = $false
        $pgExists = $false
    }

    Ensure-Volumes

    if ($pgExists) {
        if (-not (Test-ContainerRunning $PgContainer)) { Invoke-Podman @('start', $PgContainer) | Out-Null }
        Write-Ok "$PgContainer already exists"
    }
    else {
        Start-Postgres
    }
    Wait-Postgres

    if ($appExists) {
        if (-not (Test-ContainerRunning $AppContainer)) { Invoke-Podman @('start', $AppContainer) | Out-Null }
        Write-Ok "$AppContainer already exists"
    }
    else {
        Start-Artex
    }
    Wait-Artex

    if ($LanLockdown) {
        Write-Step 'Adding firewall block rules for the mirrored ports'
        foreach ($port in 8787, 8788) {
            & netsh advfirewall firewall delete rule name="ARTEX podman block $port" 2>$null | Out-Null
            & netsh advfirewall firewall add rule name="ARTEX podman block $port" dir=in action=block protocol=TCP localport=$port | Out-Null
            if ($LASTEXITCODE -ne 0) { Write-Warn "could not add rule for $port (needs an elevated shell)" }
        }
    }

    Show-Summary
    $script:ExitCode = 0
}

function Invoke-Down {
    foreach ($name in @($AppContainer, $PgContainer)) {
        if (Test-ContainerExists $name) {
            Invoke-Podman @('rm', '-f', $name) | Out-Null
            Write-Ok "removed $name"
        }
    }
    if ($Purge) {
        foreach ($vol in $AllVolumes) {
            & podman volume exists $vol 2>$null
            if ($LASTEXITCODE -eq 0) {
                Invoke-Podman @('volume', 'rm', '-f', $vol) | Out-Null
                Write-Ok "removed volume $vol"
            }
        }
    }
    if (-not $KeepMachine) { Stop-MachineIfIdle }
    $script:ExitCode = 0
}

function Test-TcpPort([int]$Port) {
    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $iar = $client.BeginConnect('127.0.0.1', $Port, $null, $null)
        if ($iar.AsyncWaitHandle.WaitOne(1500) -and $client.Connected) { return $true }
        return $false
    }
    catch { return $false }
    finally { $client.Close() }
}

function Invoke-Status {
    Write-Step 'podman machine'
    & podman machine list
    Write-Host ''
    Write-Step 'containers'
    & podman ps -a --filter "name=$AppContainer" --filter "name=$PgContainer" --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'
    Write-Host ''
    Write-Step 'volumes'
    foreach ($vol in $AllVolumes) {
        & podman volume exists $vol 2>$null
        $exists = ($LASTEXITCODE -eq 0)
        if ($exists) { Write-Host "  $vol" } else { Write-Note "$vol (absent)" }
    }
    Write-Host ''
    # Mirrored listeners live in the WSL network stack, so the Windows socket
    # table does not list them even when they answer. Probe them instead.
    Write-Step 'endpoints from Windows'
    foreach ($ep in @(
            @{ Name = 'UI'; Port = 8787 },
            @{ Name = 'proxy'; Port = 8788 },
            @{ Name = '9router'; Port = 20128 })) {
        $ok = Test-TcpPort $ep.Port
        $state = if ($ok) { 'reachable' } else { 'unreachable' }
        Write-Host ("  {0,-8} 127.0.0.1:{1}  {2}" -f $ep.Name, $ep.Port, $state)
    }
    $script:ExitCode = 0
}

function Invoke-Logs {
    if (-not (Test-ContainerExists $AppContainer)) { throw "container $AppContainer does not exist" }
    if ($Follow) { & podman logs -f $AppContainer }
    else { & podman logs --tail 200 $AppContainer }
    $script:ExitCode = 0
}

$script:ExitCode = 0
switch ($Action) {
    'up'      { Invoke-Up }
    'down'    { Invoke-Down }
    'restart' {
        $Recreate = $true
        Invoke-Up
    }
    'status'  { Invoke-Status }
    'check'   { Invoke-Check }
    'logs'    { Invoke-Logs }
    'build'   { Build-Image -Force; $script:ExitCode = 0 }
}
exit $script:ExitCode
