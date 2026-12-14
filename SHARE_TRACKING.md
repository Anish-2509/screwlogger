# Network Share Tracking (ETW) — Changes, Build & Run

This branch (`feat/share-tracking-smb-etw`) adds tracking of files copied to
**network shares** to ScrewLogger's share/DLP capture, alongside the existing
USB and browser-upload watchers. It replaces the earlier directory-watching
approach with an **ETW (Event Tracing for Windows) consumer** of the
`Microsoft-Windows-SMBClient` provider.

---

## What changed

**New: ETW-based SMB share watcher**
- `internal/agent/etw_windows.go` — a minimal ETW real-time consumer, hand-rolled
  on `advapi32.dll` + `tdh.dll` via `LazyDLL` (x/sys/windows wraps none of these).
  Start/Enable/Open/ProcessTrace + `TdhGetProperty` field decoding.
- `internal/agent/smb_watcher_windows.go` — a `ShareWatcher` that reports each
  file **written** to a `\\server\share`:
  - Keys on SMBClient **EventId 32004**, filtered to `MajorFunction == 4`
    (`IRP_MJ_WRITE`) — i.e. data *leaving* the machine, not files read from the
    share. (`MajorFunction` is a 1-byte `UINT8` in the manifest — read it as such.)
  - Catches **mapped drives, `net use` connections, and ad-hoc `\\server\share`
    copies with no mapping** — the last of which the old watcher could not see.
  - Runs **machine-wide in the SYSTEM service** and emits straight to the share
    buffer (no per-session pipe).
  - Normalizes the mapped-drive form (`\;Z:<id>\server\share\file`) to a clean
    `\\server\share\file`.

**Removed (superseded by ETW)**
- The directory-based `DRIVE_REMOTE` network watcher (`NewNetworkWatcher`) and its
  UNC-enumeration helpers (`NetUseEnum` / `WNetGetConnection`) in
  `usb_windows.go`. The drive watcher is now USB-only.
- The `-shares-probe` diagnostic (replaced by `SCREWLOGGER_ETW_DEBUG`, below).

**Noise filtering**
- SMB **named-pipe / `IPC$`** operations (e.g. `\\server\PIPE\srvsvc` RPC calls)
  are dropped — only real file copies are reported.
- Plus the existing filters: temp/partial extensions (`.tmp`, `.crdownload`, …),
  OS junk (`thumbs.db`, `desktop.ini`, …), lock files, and directories.

**Config / install**
- `capture_shares` (in `agent.yaml`) gates USB + browser-upload share tracking.
  **Default OFF.**
- `capture_smb` gates the ETW SMB network-share watcher. **Default OFF.** It only
  runs when both `capture_shares: true` and `capture_smb: true`. This deployment
  keeps SMB disabled — leave `capture_smb` false/omitted.
- `agent.exe -install … -capture-shares` bakes `capture_shares: true` into the
  generated config (SMB is still off unless you also set `capture_smb: true`).

**Debugging**
- Set env `SCREWLOGGER_ETW_DEBUG=1` to log every SMBClient `32004` event's decoded
  `MajorFunction` / `FileName`, plus a one-shot property dump of the event schema.
  Off by default; costs nothing in production.

---

## Requirements

- **Windows** (the agent and this feature are Windows-only).
- **Go** on the build machine (`C:\Program Files\Go` by default).
- **Admin / SYSTEM** to start an ETW session. The production path (the `monsvc`
  Windows service) runs as `LocalSystem`, which is always elevated — no prompts.
  For console-mode testing, run from an **elevated** terminal.

---

## Build

Binaries build from their `main` packages: `agent.exe` ← `./cmd/agent`,
`server.exe` ← `./cmd/server`.

### Release build (stamped, stripped) → `dist\`

```powershell
$VER = "2026.12.07-2"
go build -trimpath -ldflags "-s -w -X screwlogger/internal/agent.Version=$VER" -o dist\agent.exe ./cmd/agent
go build -trimpath -ldflags "-s -w" -o dist\server.exe ./cmd/server
```

- `-trimpath` keeps local paths out of the binary.
- `-s -w` strips debug info (~30% smaller).
- `-X …agent.Version=` stamps the version shown by `agent.exe -version` and used
  by auto-update.

### Dev build + run (one command)

`scripts\dev-run.ps1` builds both and runs them locally (server in the
background, agent in the foreground). Run from an **elevated** PowerShell so ETW
works:

```powershell
# build + run both (Ctrl+C stops both)
powershell -ExecutionPolicy Bypass -File scripts\dev-run.ps1

# build only
powershell -ExecutionPolicy Bypass -File scripts\dev-run.ps1 -Build
```

It preflight-checks that `:8080` is free and the `monsvc` service isn't running
(both would conflict), then starts the server (`log → .run\server.log`) and runs
the agent against `.run\agent.yaml`.

> A Bash version (`scripts\dev-run.sh`) exists for Git Bash users. It does **not**
> work under WSL (WSL would build Linux binaries). On Windows, prefer the
> PowerShell script.

---

## Run

### Local / dev

1. `powershell -ExecutionPolicy Bypass -File scripts\dev-run.ps1` (elevated).
2. Copy a file to a network share (`Z:\` or `\\server\share`).
3. Watch the agent log for `share(network): <file> -> \\server\share`.
4. Dashboard: **http://localhost:8080** → admin / `test123` → **File sharing**.

### Production

1. **Server** (once, central box) — with auto-update serving enabled:
   ```powershell
   server.exe -db C:\screwlogger\screwlogger.db -addr :8080 -admin-password <STRONG-PW> `
              -agent-binary C:\screwlogger\agent.exe -agent-version 2026.12.07-2
   ```
2. **Enroll** each device (on the server) to get its token:
   ```powershell
   server.exe -db C:\screwlogger\screwlogger.db -enroll "PC-NAME"
   ```
3. **Install** the agent on each device (via your MDM/GPO/RMM, elevated). The
   `.exe` self-installs as the SYSTEM service — no script on the target:
   ```
   agent.exe -install -server http://YOUR-SERVER:8080 -token sl_xxxx -capture-shares
   ```
   Uninstall: `agent.exe -uninstall`.

**Rolling out a new agent version:** drop the new `agent.exe` on the server, bump
`-agent-version`, restart the server. Agents self-update within ~6h (hash-based,
exactly once).

---

## What gets captured

- **Any file, any extension** written to a network share — `.psd`, `.xlsx`,
  `.pdf`, `.zip`, source, etc. Capture is keyed on the SMB write, not file type.
- An **archive is captured as a single file** (e.g. `backup.zip`), **not** its
  contents. We do not open or enumerate archives.
- `size_bytes` may be **0** for network events: the SYSTEM service lacks the
  user's share credentials to stat the file. The file name and destination are
  the point.

---

## Notes & caveats

- **Elevation:** console mode needs an elevated terminal for ETW; the SYSTEM
  service is always elevated. `StartTrace … Access is denied` means not elevated.
- **HTTPS:** in production the device token travels in a header — put the server
  behind TLS (reverse proxy) and use `https://…` in the install command.
- **Server at boot:** `server.exe` is a console process, not yet a Windows
  service. For unattended boot, register it with Task Scheduler (at startup).
- Downstream (buffer, shipper, ingest, store, dashboard) is medium-agnostic — a
  network share event looks identical in the UI whichever watcher produced it.
