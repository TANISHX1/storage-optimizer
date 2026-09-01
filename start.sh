#!/bin/bash
# ==============================================================================
# Dentry Unified Server Startup Script
# Launches both Python ML Layer (:8000) and Go Core Engine (:8080) concurrently
# ==============================================================================

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$PROJECT_ROOT" || exit 1

echo "========================================================"
echo "  Starting Dentry Storage Optimizer & AI Platform"
echo "========================================================"

# Cleanup function on Ctrl+C / SIGINT
cleanup() {
    echo -e "\n[!] Shutting down all Dentry services gracefully..."
    if [ -n "$PY_PID" ]; then
        kill "$PY_PID" 2>/dev/null
    fi
    if [ -n "$GO_PID" ]; then
        kill "$GO_PID" 2>/dev/null
    fi
    wait 2>/dev/null
    echo "[✓] All services stopped."
    exit 0
}

trap cleanup SIGINT SIGTERM

# 1. Start Python ML Layer (:8000)
echo "[1/2] Starting Python ML Forecasting Engine on http://127.0.0.1:8000..."
cd "$PROJECT_ROOT/python-layer" || exit 1
python3 -m uvicorn service:app --host 127.0.0.1 --port 8000 &
PY_PID=$!

# Wait briefly for Python server initialization
sleep 2

# 2. Start Go Core Engine (:8080)
echo "[2/2] Starting Go Core REST API & Web Dashboard on http://127.0.0.1:8080..."
cd "$PROJECT_ROOT/go-core" || exit 1

if [ ! -f "bin/dentry" ]; then
    echo "[!] Building Go Core binary..."
    go build -o bin/dentry cmd/storage-optimizer/main.go || exit 1
fi

./bin/dentry serve --port 8080 &
GO_PID=$!

echo "========================================================"
echo "  Dentry Ecosystem Active!"
echo "    - Dashboard & REST API: http://127.0.0.1:8080"
echo "    - AI ML Forecasting API: http://127.0.0.1:8000"
echo "    Press Ctrl+C to terminate all services"
echo "========================================================"

# Wait for background processes
wait $GO_PID $PY_PID
