#!/bin/bash
# ==============================================================================
# Dentry Unified Startup Script (Pure Go + Unix Domain Socket + Fyne Native UI)
# ==============================================================================
set -euo pipefail

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SOCK_PATH="${XDG_RUNTIME_DIR:-/tmp}/dentry.sock"

echo "========================================================"
echo "  Starting Dentry (Go Core UDS + Native Fyne Desktop)"
echo "========================================================"

# Build Go Core daemon if missing
if [ ! -f "$PROJECT_ROOT/go-core/bin/dentry" ]; then
    echo "[1/2] Building Go Core binary..."
    (cd "$PROJECT_ROOT/go-core" && go build -o bin/dentry cmd/storage-optimizer/main.go)
fi

# Build Fyne desktop binary if missing
if [ ! -f "$PROJECT_ROOT/desktop/bin/dentry-desktop" ]; then
    echo "[2/2] Building Fyne Desktop binary..."
    (cd "$PROJECT_ROOT/desktop" && go build -tags wayland -o bin/dentry-desktop .)
fi

# Launch daemon in background if socket is not already active
DAEMON_PID=""
cleanup() {
    if [ -n "$DAEMON_PID" ]; then
        kill "$DAEMON_PID" 2>/dev/null || true
        wait "$DAEMON_PID" 2>/dev/null || true
    fi
}
trap cleanup SIGINT SIGTERM EXIT

"$PROJECT_ROOT/go-core/bin/dentry" serve --socket "$SOCK_PATH" &
DAEMON_PID=$!

for _ in $(seq 1 40); do
    if [ -S "$SOCK_PATH" ]; then
        break
    fi
    sleep 0.1
done

echo "  Unix Socket: $SOCK_PATH"
echo "  Dev check:   curl --unix-socket $SOCK_PATH http://dentry/api/v1/health"

exec "$PROJECT_ROOT/desktop/bin/dentry-desktop" --socket "$SOCK_PATH" "$@"
