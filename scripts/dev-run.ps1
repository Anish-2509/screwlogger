<#
dev-run.ps1 - build the ScrewLogger server + agent and run both locally.

Compiles cmd/server and cmd/agent into .run\bin, starts the server in the
background (log -> .run\server.log), then runs the agent in the foreground
(console mode) against .run\agent.yaml so you see its live log. Ctrl+C stops the
agent and the script stops the server too.

Run from an ELEVATED PowerShell (Run as administrator): the agent's ETW
network-share watcher needs admin to start its trace session. Without elevation
everything else still runs; only network-share capture is disabled.

  powershell -ExecutionPolicy Bypass -File scripts\dev-run.ps1           # build + run
  powershell -ExecutionPolicy Bypass -File scripts\dev-run.ps1 -Build    # build only
#>
param([switch]$Build)
$ErrorActionPreference = 'Stop'

# Always operate from the repo root (this script lives in scripts\).
Set-Location (Join-Path $PSScriptRoot '..')

$run = '.run'
$bin = Join-Path $run 'bin'
$db  = Join-Path $run 'data\screwlogger.db'
$cfg = Join-Path $run 'agent.yaml'
New-Item -ItemType Directory -Force -Path $bin, (Join-Path $run 'data') | Out-Null

Write-Host '==> building server + agent'
& go build -o "$bin\server.exe" ./cmd/server
& go build -o "$bin\agent.exe" ./cmd/agent
Write-Host "    built $bin\server.exe and $bin\agent.exe"

if ($Build) { Write-Host '==> -Build: not running'; exit 0 }

if (-not (Test-Path $cfg)) {
    Write-Error "$cfg not found. The agent needs its config (server_url, token, capture_shares)."
    exit 1
}

# Preflight: a second server on :8080 would fail to bind, and a running monsvc
# service would double-capture. Warn rather than clobber the user's setup.
if (Get-NetTCPConnection -LocalPort 8080 -State Listen -ErrorAction SilentlyContinue) {
    Write-Error 'Port :8080 is already in use (another server, or the monsvc service). Stop it first.'
    exit 1
}
$svc = Get-Service monsvc -ErrorAction SilentlyContinue
if ($svc -and $svc.Status -eq 'Running') {
    Write-Warning 'monsvc service is RUNNING; it will capture shares too (duplicate rows). Consider: .\dist\agent.exe -uninstall'
}

Write-Host '==> starting server on :8080 (log: .run\server.log)'
$server = Start-Process -FilePath "$bin\server.exe" `
    -ArgumentList '-db', $db, '-addr', ':8080', '-admin-password', 'test123', `
                  '-agent-binary', "$bin\agent.exe", '-agent-version', 'dev' `
    -RedirectStandardError "$run\server.log" -RedirectStandardOutput "$run\server.out.log" `
    -NoNewWindow -PassThru
Start-Sleep -Seconds 1
if ($server.HasExited) {
    Write-Error "server exited immediately. See $run\server.log:"
    Get-Content "$run\server.log" -Tail 20 -ErrorAction SilentlyContinue
    exit 1
}

Write-Host '    dashboard: http://localhost:8080   (admin / test123)'
Write-Host '==> running agent (Ctrl+C stops both)'
Write-Host ''
try {
    # Foreground: the agent's log prints here; Ctrl+C returns and runs finally.
    & "$bin\agent.exe" -config $cfg
}
finally {
    if (-not $server.HasExited) {
        Write-Host ''
        Write-Host "==> stopping server (pid $($server.Id))"
        Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue
    }
}
