# Dentry — Intelligent Storage Optimizer (Linux)

A native Linux storage optimizer written in Go with a concurrent POSIX scanner, SQLite WAL-mode index, multi-pass SHA-256 deduplication, staleness scoring, pure-Go time-series forecasting (`syscall.Statfs` capacity tracking), FreeDesktop XDG Trash cleanup with an immutable audit log, an HTTP-over-Unix-socket daemon, a cross-distro **Fyne v2** native desktop UI, and thin file-manager context-menu hooks.

---

## Architecture

```text
  Linux File Managers (Nautilus / Dolphin / Thunar)
           │  right-click "Scan with Dentry"
           ▼
  Fyne Native Desktop App (desktop/)          CLI (go-core/bin/dentry)
           │                                          │
           └──── HTTP over Unix Domain Socket ────────┘
                 $XDG_RUNTIME_DIR/dentry.sock (mode 0600)
                 (opt-in --tcp 127.0.0.1:8080 for dev debugging)
                            │
                            ▼
             Go Systems Core (go-core/)
      ┌──────────────────────────────────────────┐
      │ • scanner  — mutex/cond worker pool      │
      │ • dedup    — size → 4 KiB → SHA-256      │
      │ • stale    — mtime/atime decay scoring   │
      │ • action   — XDG Trash + audit trail     │
      │ • ml       — linear/poly2/Holt + statfs  │
      │ • db       — single-writer SQLite (WAL)  │
      └──────────────────────────────────────────┘
                            │
                            ▼
                   data/optimizer.db
```

---

## Quickstart

### Build & Launch Everything

```bash
./start.sh
```

`start.sh` builds missing binaries (`go-core/bin/dentry` and `desktop/bin/dentry-desktop`), starts the daemon on `$XDG_RUNTIME_DIR/dentry.sock`, and opens the native Fyne window.

### Manual Build

```bash
# 1. Go Core Daemon & CLI
cd go-core
go test ./...
go build -o bin/dentry cmd/storage-optimizer/main.go

# 2. Fyne Native Desktop UI (Wayland build tag; omit -tags wayland if libXxf86vm-devel is installed)
cd ../desktop
go build -tags wayland -o bin/dentry-desktop .
```

### Install File-Manager Context Menu Hooks

```bash
./integrations/install-hooks.sh
```

Installs:
- XDG app menu entry (`~/.local/share/applications/dentry.desktop`)
- GNOME Files / Nautilus script (`Scan with Dentry`)
- KDE Dolphin service menu (`Scan with Dentry`)
- Instructions for Thunar (XFCE) Custom Action

---

## CLI Reference (`go-core/bin/dentry`)

```bash
# Start daemon over Unix socket (mode 0600)
./go-core/bin/dentry serve

# Opt-in TCP listener for local dev debugging
./go-core/bin/dentry serve --tcp 127.0.0.1:8080

# Debug Unix socket directly with curl
curl --unix-socket "${XDG_RUNTIME_DIR:-/tmp}/dentry.sock" http://dentry/api/v1/health

# Scan & index a directory
./go-core/bin/dentry scan /path/to/scan --workers 12

# Find duplicate clusters (multi-pass: size → 4 KiB partial hash → SHA-256)
./go-core/bin/dentry duplicates

# List stale files inactive for N+ days
./go-core/bin/dentry stale --days 60 --min-score 0.05 --limit 50

# Run pure-Go ML forecast & full analysis (uses real statfs partition capacity)
./go-core/bin/dentry forecast --root /path/to/scan --days 30
./go-core/bin/dentry analysis --root /path/to/scan

# View recent scan snapshots
./go-core/bin/dentry snapshots --limit 20

# Safe cleanup & restore
./go-core/bin/dentry delete --ids 101,102 --mode trash
./go-core/bin/dentry delete --ids 103 --mode permanent
./go-core/bin/dentry restore --id 1
./go-core/bin/dentry actions --limit 50
```

---

## Daemon API Endpoints (HTTP-over-UDS)

| Method | Route | Description |
| :--- | :--- | :--- |
| `GET` | `/api/v1/health` | Service health & transport info |
| `GET` | `/api/v1/stats` | Indexed totals, hardlink-aware duplicate waste, stale totals, category breakdown |
| `GET` | `/api/v1/roots` | Distinct indexed root paths |
| `POST` | `/api/v1/scan` | Start background scan (`{"path":"...", "workers":12}`) |
| `GET` | `/api/v1/scan/status` | Live scan progress |
| `GET` | `/api/v1/files/duplicates` | Paginated duplicate clusters (read-only) |
| `POST` | `/api/v1/files/duplicates/rehash` | Trigger full duplicate re-hash |
| `GET` | `/api/v1/files/duplicates/breakdown` | Extension/directory duplicate wasted-bytes breakdown |
| `GET` | `/api/v1/files/stale` | Paginated stale files (`days`, `min_score`, `page`, `limit`) |
| `GET` | `/api/v1/files/stale/breakdown` | Stale extension breakdown |
| `GET` | `/api/v1/files/browse?path=...` | Directory browser scoped to indexed scan roots |
| `GET` | `/api/v1/snapshots` | Most recent scan snapshots ordered chronologically |
| `GET` | `/api/v1/forecast?root=...&days=30` | Per-root Go ML growth forecast (Linear / Poly2 / Holt Damped) |
| `GET` | `/api/v1/analysis?root=...` | Full analysis: `statfs` disk usage + forecast + capacity + recommendations |
| `POST` | `/api/v1/actions` | Execute `trash` (XDG Trash) or `permanent` delete |
| `POST` | `/api/v1/actions/restore` | Restore trashed file and mark audit log row as `restored` |
| `GET` | `/api/v1/actions/history` | Immutable cleanup audit trail |

---

## Key Technical Notes

- **Staleness scoring (`internal/stale`)**: `effectiveAgeDays = 0.70*mtimeAge + 0.30*atimeAge`, `base = 1 - exp(-effectiveAgeDays / 180)`, multiplied by category/path weights (`system_protected: 0.01`, `crash_dump: 1.40`, `system_log: 1.35`, `temp: 1.30`, `system_cache: 1.10`).
- **System classification (`internal/scanner`)**: OS protected prefixes (`/usr/`, `/bin/`, `/sbin/`, `/lib/`, `/etc/`, `/boot/`, `/sys/`, `/proc/`, `/dev/`, `/opt/`) are anchored with `strings.HasPrefix` so user projects under `/home/` (e.g., `venv/bin/`, `src/lib/`) are classified as `user`.
- **Rescan existing databases**: If you have an older `data/optimizer.db` indexed before the `ClassifyPath` fix, rescan your directories so old false-positive `system_protected` rows are refreshed.
- **XDG Trash safety (`internal/action`)**: Verifies `inode`, `dev`, and `size` via `lstat` before mutation, escapes `.trashinfo` paths per segment per the FreeDesktop specification, logs permanent deletes only after `os.Remove` succeeds, and marks restored entries `status='restored'` instead of deleting audit history.
- **Pure-Go ML (`internal/ml`)**: Replaces the previous Python service (`python-layer/` removed). Evaluates Linear Regression, Degree-2 Polynomial Regression, and Holt's Damped Trend on a holdout split per root (never mixes unrelated directories) and computes disk utilization from real `syscall.Statfs`.
- **Database v2 & Summary Cache (`internal/db`)**: Uses `PRAGMA user_version = 2`, normalized `dirs(id, path)` + `files.dir_id`, a materialized `duplicate_groups` summary table, and a generation-versioned in-memory cache (`cache.go`) with debounced background warming. See [`docs/09-performance-baseline-audit.md`](docs/09-performance-baseline-audit.md) for measured benchmarks.
- **Native Desktop UI (`desktop/`)**: Fyne v2 app using a dark native-Linux theme (`theme.go`), left sidebar navigation, segmented disk bar, responsive forecast chart (`widgets.go`), and auto-launched UDS daemon.

---

## Directory Layout

```text
storage-optimizer/
├── go-core/          # Go daemon, CLI, scanner, dedup, stale, action, db, api, ml
├── desktop/          # Cross-distro native Fyne v2 desktop UI (talks over UDS)
├── integrations/     # Nautilus, Dolphin, Thunar & XDG desktop hooks
├── shared/schema.sql # Canonical SQLite schema
├── data/             # Runtime SQLite database (gitignored)
├── gui/              # Legacy Wails frontend (kept for reference)
├── docs/             # Architecture & design documentation
└── start.sh          # Launches Go UDS daemon + Fyne desktop UI
```
