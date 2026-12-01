#!/usr/bin/env pwsh
#Requires -Version 5.1
<#
.SYNOPSIS
    The `artex` command for the Podman-on-Windows stack.

.DESCRIPTION
    Plain-word front end over scripts/podman.ps1. The engine does the container
    work; this file adds the verbs that only make sense to a person (open, setup,
    token, llm, shell) and the help text.

    It is what the Windows launcher (~/.local/bin/artex.cmd), the Git Bash shim
    (~/.local/bin/artex) and the Start Menu shortcut all call.

.EXAMPLE
    artex start
    artex open
    artex check
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)]
    [string]$Command = 'status',

    [Parameter(Position = 1, ValueFromRemainingArguments = $true)]
    [string[]]$Rest
)

$ErrorActionPreference = 'Continue'

# -v / -Verbose / --verbose / -ShowCommands make the engine echo every podman
# command it runs, so the output shows the engine at work rather than only its
# results. -v is a common parameter abbreviation, so read it from the preference.
$ShowCommands = ($VerbosePreference -eq 'Continue')
$Filtered = @()
foreach ($a in $Rest) {
    if ($a -in @('-ShowCommands', '--show-commands', '--verbose', '-Verbose')) { $ShowCommands = $true }
    else { $Filtered += $a }
}
$Rest = $Filtered

# Switches (-Purge, -Build, -Recreate, -LanLockdown, -KeepMachine) pass through to
# the engine; they are not commands of their own.
$EngineSwitches = @($Rest | Where-Object { $_ -match '^-[A-Za-z]' })

$RepoRoot     = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$Engine       = Join-Path $RepoRoot 'scripts\podman.ps1'
$AppContainer = 'artex'
$Url          = 'http://127.0.0.1:8787'

function Write-Err([string]$Message) { Write-Host $Message -ForegroundColor Red }

function Invoke-Engine {
    param([string[]]$EngineArgs)
    if (-not (Test-Path -LiteralPath $Engine)) {
        Write-Err "engine not found: $Engine"
        $script:EngineExit = 1
        return
    }
    if ($ShowCommands) { $EngineArgs = @($EngineArgs) + @('-ShowCommands') }
    # A child powershell keeps output streaming and gives a reliable exit code.
    & powershell -NoProfile -ExecutionPolicy Bypass -File $Engine @EngineArgs
    $script:EngineExit = $LASTEXITCODE
}

function Read-DotEnv([string]$Path) {
    $map = @{}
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

function Test-AppRunning {
    & podman container exists $AppContainer 2>$null
    if ($LASTEXITCODE -ne 0) { return $false }
    return ((& podman inspect --format '{{.State.Running}}' $AppContainer 2>$null) -eq 'true')
}

function Show-Token {
    if (-not (Test-AppRunning)) {
        Write-Err 'ARTEX is not running. Start it with: artex start'
        $script:EngineExit = 1
        return
    }
    $logs = & podman logs $AppContainer 2>&1
    $hit = $logs | Select-String -Pattern 'Setup token for the /setup page:\s*(\S+)' | Select-Object -Last 1
    if ($hit) {
        Write-Host $hit.Matches[0].Groups[1].Value
        $script:EngineExit = 0
        return
    }
    $note = $logs | Select-String -Pattern 'setup token' | Select-Object -Last 1
    if ($note) { Write-Host $note.Line.Trim() } else { Write-Host 'No setup token in the log (setup may already be complete).' }
    $script:EngineExit = 0
}

function Show-Dns {
    # Read-only. ARTEX never sets DNS; this prints what the adapter uses, who
    # actually answers on it, and what DHCP offered, so nothing is ambiguous.
    $route = Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
        Sort-Object RouteMetric | Select-Object -First 1
    if (-not $route) { Write-Err 'no default route'; $script:EngineExit = 1; return }
    $adapter = Get-NetAdapter -InterfaceIndex $route.InterfaceIndex -ErrorAction SilentlyContinue
    $ip = Get-NetIPInterface -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4
    $servers = @((Get-DnsClientServerAddress -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4).ServerAddresses | Where-Object { $_ })
    $dhcpDns = (Get-ItemProperty -Path "HKLM:\SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces\$($adapter.InterfaceGuid)" -ErrorAction SilentlyContinue).DhcpNameServer

    Write-Host "adapter: $($adapter.Name) (DHCP=$($ip.Dhcp))"
    Write-Host "DNS:     $(if ($servers.Count) { $servers -join ', ' } else { 'automatic' })"
    foreach ($server in $servers) {
        $ep = Get-NetUDPEndpoint -LocalAddress $server -LocalPort 53 -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($ep) {
            $owner = (Get-Process -Id $ep.OwningProcess -ErrorAction SilentlyContinue).ProcessName
            if ($owner) { Write-Host "served by: $owner (a local DNS proxy on $server)"; break }
        }
    }
    if ($dhcpDns) { Write-Host "DHCP offered: $dhcpDns" }
    Write-Host ''
    Write-Host 'ARTEX does not set or change DNS; it only reads this.'
    if ($servers -match '^127\.') {
        Write-Host 'Those 127.x servers come from a VPN client (Cloudflare WARP), not from ARTEX.'
        Write-Host 'To fall back to the DHCP servers:  warp-cli disconnect   (warp-cli connect to undo)'
    }
    $script:EngineExit = 0
}

function Show-Llm {
    $envMap = Read-DotEnv (Join-Path $RepoRoot '.env')
    $provider = $envMap['ARTEX_LLM_PROVIDER']
    $model = $envMap['ARTEX_LLM_MODEL']
    $base = $envMap['ARTEX_LLM_BASE_URL']
    Write-Host "provider: $provider"
    Write-Host "model:    $model"
    Write-Host "base URL: $base"

    if (-not $base) { $script:EngineExit = 0; return }
    $modelsUrl = $base.TrimEnd('/') + '/models'
    if (-not (Test-AppRunning)) {
        Write-Host 'container: not running (start it with: artex start)'
        $script:EngineExit = 0
        return
    }
    $py = "import json,urllib.request;d=json.load(urllib.request.urlopen('$modelsUrl',timeout=8));print(len(d.get('data',[])), '$model' in [m['id'] for m in d.get('data',[])])"
    $out = & podman exec $AppContainer python3 -c $py 2>&1
    $last = ($out | Select-Object -Last 1)
    if ($last -match '^(\d+)\s+(True|False)$') {
        $count = $Matches[1]
        $present = $Matches[2]
        Write-Host "endpoint: reachable from the container ($count models, model present: $present)"
        $script:EngineExit = 0
    }
    else {
        Write-Host "endpoint: not reachable from the container: $last"
        $script:EngineExit = 1
    }
}

function Show-Help {
    Write-Host ''
    Write-Host '  artex            show whether ARTEX is running'
    Write-Host '  artex start      start it (starts the podman machine too)'
    Write-Host '  artex stop       stop it and power the VM down (your data is kept)'
    Write-Host '  artex restart    recreate both containers'
    Write-Host '  artex open       open the web page'
    Write-Host '  artex setup      open the first-run setup page'
    Write-Host '  artex token      show the setup token'
    Write-Host '  artex llm        show which AI model it uses and whether it is reachable'
    Write-Host '  artex dns        show the adapter DNS, who serves it, and how to drop it'
    Write-Host '  artex check      verify networking, 9router, the UI and isolation'
    Write-Host '  artex logs [n]   show the last n log lines'
    Write-Host '  artex follow     watch the log live (Ctrl+C to stop)'
    Write-Host '  artex shell      open a shell in the ARTEX container'
    Write-Host '  artex build      rebuild the image from this checkout'
    Write-Host '  artex start -v   same, but echo every podman command it runs'
    Write-Host ''
    Write-Host "  Address: $Url"
    Write-Host ''
}

$script:EngineExit = 0

switch ($Command.ToLowerInvariant()) {
    'start'   { Invoke-Engine (@('up') + $EngineSwitches) }
    'up'      { Invoke-Engine (@('up') + $EngineSwitches) }
    'stop'    { Invoke-Engine (@('down') + $EngineSwitches) }
    'down'    { Invoke-Engine (@('down') + $EngineSwitches) }
    'restart' { Invoke-Engine (@('restart') + $EngineSwitches) }
    'status'  { Invoke-Engine (@('status') + $EngineSwitches) }
    'check'   { Invoke-Engine (@('check') + $EngineSwitches) }
    'build'   { Invoke-Engine (@('build') + $EngineSwitches) }

    'open'  { Start-Process $Url; $script:EngineExit = 0 }
    'setup' { Start-Process "$Url/setup"; $script:EngineExit = 0 }
    'token' { Show-Token }
    'dns'   { Show-Dns }
    'llm'   { Show-Llm }

    'logs' {
        $tail = 200
        if ($Rest.Count -ge 1 -and $Rest[0] -match '^\d+$') { $tail = [int]$Rest[0] }
        & podman logs --tail $tail $AppContainer
        $script:EngineExit = $LASTEXITCODE
    }
    'follow' {
        & podman logs -f $AppContainer
        $script:EngineExit = $LASTEXITCODE
    }
    'shell' {
        if (-not (Test-AppRunning)) {
            Write-Err 'ARTEX is not running. Start it with: artex start'
            $script:EngineExit = 1
        }
        else {
            & podman exec -it $AppContainer bash
            $script:EngineExit = $LASTEXITCODE
        }
    }

    'help'    { Show-Help }
    '-h'      { Show-Help }
    '--help'  { Show-Help }
    default {
        Write-Err "unknown command: $Command"
        Show-Help
        $script:EngineExit = 2
    }
}

exit $script:EngineExit
