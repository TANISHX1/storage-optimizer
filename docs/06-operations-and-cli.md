# 06 — Operations & CLI Reference

Instructions for building, running, testing, and integrating Dentry on Linux.

---

## 1. Build & Launch

### Quickstart (Recommended)
```bash
./start.sh
```
Builds any missing binaries, starts `go-core/bin/dentry serve` on `$XDG_RUNTIME_DIR/dentry.sock`, and launches `desktop/bin/dentry-desktop`.

### Manual Build
```bash
# 1. Go Core daemon & CLI
cd go-core
go vet ./...
go test -count=1 ./...
go build -o bin/dentry cmd/storage-optimizer/main.go

# 2. Fyne v2 native desktop UI
# (-tags wayland is used when libXxf86vm-devel is not installed)
cd ../desktop
go vet -tags wayland ./...
go build -tags wayland -o bin/dentry-desktop .
```

### Launch Options
```bash
# Desktop UI (auto-starts daemon if socket is not already running)
./desktop/bin/dentry-desktop

# Jump directly into scanning a folder
./desktop/bin/dentry-desktop --scan ~/Downloads

# Custom socket path
./desktop/bin/dentry-desktop --socket /tmp/dentry-custom.sock
```

### File-Manager Context Menu Hooks
```bash
./integrations/install-hooks.sh
```
Installs:
- App menu entry (`~/.local/share/applications/dentry.desktop`)
- GNOME Files / Nautilus script (`Scan with Dentry`)
- KDE Dolphin service menu (`Scan with Dentry`)
- Prints the one-line XFCE Thunar Custom Action (`dentry-desktop --scan %f`)

---

## 2. Daemon & Unix Socket Debugging

```bash
# Start daemon over Unix socket (default, mode 0600)
./go-core/bin/dentry serve

# Opt-in TCP listener for local debugging only
./go-core/bin/dentry serve --tcp 127.0.0.1:8080

# Query Unix socket directly with curl
SOCK="${XDG_RUNTIME_DIR:-/tmp}/dentry.sock"
curl --unix-socket "$SOCK" http://dentry/api/v1/health | jq .
curl --unix-socket "$SOCK" http://dentry/api/v1/stats | jq .
curl --unix-socket "$SOCK" "http://dentry/api/v1/analysis?days=30" | jq .
curl --unix-socket "$SOCK" -X POST http://dentry/api/v1/scan \
  -H "Content-Type: application/json" \
  -d '{"path": "/home/user/Documents", "workers": 12}' | jq .
```

---

## 3. Standalone CLI Reference (`go-core/bin/dentry`)

| Command | Example | Notes |
| :--- | :--- | :--- |
| `serve` / `api` | `dentry serve [--socket path] [--tcp addr]` | Starts HTTP-over-UDS daemon |
| `scan <path>` | `dentry scan ~/Documents --workers 12` | Concurrent scan, prune, score, dedup, snapshot |
| `duplicates` | `dentry duplicates [--full] [--workers N]` | Multi-pass dedup report (`--full` forces rehash) |
| `stale` | `dentry stale --days 60 --min-score 0.05 --limit 50` | Ranked inactive/junk files |
| `forecast` | `dentry forecast --root ~/Documents --days 30` | Pure-Go ML growth forecast |
| `analysis` | `dentry analysis --root ~/Documents --days 365` | `statfs` usage + forecast + recommendations |
| `snapshots` | `dentry snapshots --limit 20` | Latest snapshots chronologically |
| `delete` | `dentry delete --ids 101,102 --mode trash` | `trash` (XDG) or `permanent` |
| `restore` | `dentry restore --id 1` | Restores trashed file, marks log `restored` |
| `actions` | `dentry actions --limit 50` | Immutable audit log |

Common flags: `--db <path>` (default `data/optimizer.db`), `--schema <path>` (default `shared/schema.sql`).

> **Upgrading from older scans**: Re-run `dentry scan <dir>` on previously indexed folders so the anchored `ClassifyPath` fix clears old false-positive `system_protected` rows under `/home/`.

---

## 4. Testing & SQLite Inspection

```bash
# Run all Go unit tests (action, api, db, dedup, ml, scanner, stale)
cd go-core && go test -v -count=1 ./...

# Quick SQLite inspection
sqlite3 data/optimizer.db "SELECT category, COUNT(*), SUM(size) FROM files GROUP BY category;"
sqlite3 data/optimizer.db "SELECT id, file_path, action_mode, status, datetime(performed_at, 'unixepoch') FROM actions_log ORDER BY id DESC LIMIT 20;"
sqlite3 data/optimizer.db "SELECT id, datetime(scanned_at, 'unixepoch'), root_path, total_files, total_bytes FROM scan_snapshots ORDER BY scanned_at DESC LIMIT 20;"
```
