#!/usr/bin/env bash
#
# dev-run.sh — build the ScrewLogger server + agent and run both locally.
#
# It compiles cmd/server and cmd/agent, starts the server in the background, then
# runs the agent in the foreground (console mode) against .run/agent.yaml so you
# see its live log. Ctrl+C stops the agent and the script stops the server too.
#
# Run it from an ELEVATED shell (Git Bash "Run as administrator"): the agent's
# ETW network-share watcher needs admin to start its trace session. Without
# elevation everything else still runs; only network-share capture is disabled.
#
#   scripts/dev-run.sh            # build both, run both
#   scripts/dev-run.sh --build    # just build into .run/bin, don't run
#
set -euo pipefail

# Always operate from the repo root (this script lives in scripts/).
cd "$(dirname "$0")/.."

# Ensure `go` is reachable. Git Bash launched from PowerShell often lacks the Go
# install dir on PATH even when `go` works fine in PowerShell.
if ! command -v go >/dev/null 2>&1; then
	for d in "/c/Program Files/Go/bin" "$HOME/go/bin" "/c/Go/bin"; do
		if [ -x "$d/go.exe" ] || [ -x "$d/go" ]; then
			PATH="$d:$PATH"
			break
		fi
	done
fi
if ! command -v go >/dev/null 2>&1; then
	echo "ERROR: 'go' not found on PATH (tried common install dirs)." >&2
	echo "       In PowerShell, (Get-Command go).Source shows where Go is;" >&2
	echo "       add that folder to PATH, then re-run." >&2
	exit 1
fi

RUN=.run
BIN="$RUN/bin"
DB="$RUN/data/screwlogger.db"
CFG="$RUN/agent.yaml"
mkdir -p "$BIN" "$RUN/data"

echo "==> building server + agent"
go build -o "$BIN/server.exe" ./cmd/server
go build -o "$BIN/agent.exe" ./cmd/agent
echo "    built $BIN/server.exe and $BIN/agent.exe"

if [ "${1:-}" = "--build" ]; then
	echo "==> --build: not running"
	exit 0
fi

if [ ! -f "$CFG" ]; then
	echo "ERROR: $CFG not found — the agent needs its config (server_url, token, capture_shares)." >&2
	exit 1
fi

# Preflight: a second server on the same port would fail, and a running monsvc
# service would double-capture. Warn rather than clobber the user's setup.
if netstat -ano 2>/dev/null | grep -qE ':8080[[:space:]]+.*LISTENING'; then
	echo "ERROR: something is already listening on :8080 (another server, or the monsvc service's)." >&2
	echo "       Stop it first, or this server can't bind." >&2
	exit 1
fi
if sc query monsvc 2>/dev/null | grep -q RUNNING; then
	echo "WARNING: the monsvc service is RUNNING — it will capture shares too (duplicate rows)." >&2
	echo "         Consider: .run/bin/agent.exe -uninstall   (then re-run this)." >&2
fi

echo "==> starting server on :8080 (log: $RUN/server.log)"
"$BIN/server.exe" -db "$DB" -addr :8080 -admin-password test123 \
	-agent-binary "$BIN/agent.exe" -agent-version dev >"$RUN/server.log" 2>&1 &
SERVER_PID=$!

# Stop the server whenever this script exits (Ctrl+C, agent exit, or error).
cleanup() {
	echo
	echo "==> stopping server (pid $SERVER_PID)"
	kill "$SERVER_PID" 2>/dev/null || true
	wait "$SERVER_PID" 2>/dev/null || true
}
trap cleanup EXIT

sleep 1
if ! kill -0 "$SERVER_PID" 2>/dev/null; then
	echo "ERROR: server exited immediately — see $RUN/server.log:" >&2
	tail -n 20 "$RUN/server.log" >&2 || true
	exit 1
fi

echo "    dashboard: http://localhost:8080   (admin / test123)"
echo "==> running agent (Ctrl+C stops both)"
echo
# Foreground: the agent's log prints here; Ctrl+C returns and triggers cleanup.
"$BIN/agent.exe" -config "$CFG"
