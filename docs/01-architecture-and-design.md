# 01 — System Architecture & Design

## 1. System Vision & Problem Statement

Modern developer workstations and Linux desktops accumulate disk bloat quietly: build artifacts, duplicate assets, unrotated logs (`/var/log`), crash dumps (`/var/crash`), and stale temporary files (`/tmp`).

**Dentry — Intelligent Storage Optimizer (Linux)** is a pure-Go, concurrency-safe systems tool that:
1. **Concurrently indexes filesystem trees** using a deadlock-free bounded worker pool.
2. **Classifies paths into 6 tiers** (`system_protected`, `system_log`, `crash_dump`, `temp`, `system_cache`, `user`) with root-anchored OS protection.
3. **Detects exact duplicates** with a multi-pass pipeline (size buckets → 4 KiB partial hash → streaming 64 KiB SHA-256) and hardlink-aware Inode math.
4. **Scores staleness** (`0.00–1.00`) using exponential decay over weighted `mtime`/`atime` plus category/path weights.
5. **Forecasts growth & capacity natively in Go** (`internal/ml/`) using holdout-evaluated Linear Regression, Degree-2 Polynomial, and Holt Damped-Trend models paired with real `syscall.Statfs` partition metrics.
6. **Executes human-confirmed cleanup** (`trash` or `permanent`) with `inode`/`dev`/`size` pre-checks, FreeDesktop XDG Trash compliance, and an immutable `actions_log`.

---

![System Architecture](architecture.svg)

![System Workflow](workflow.svg)

> *Note: Earlier SVG diagrams show the pre-migration layout. The current layout below reflects the pure-Go UDS + Fyne architecture.*

---

## 2. Repository Topology

```text
storage-optimizer/
├── go-core/
│   ├── cmd/storage-optimizer/main.go # CLI entrypoint & daemon launcher
│   ├── internal/
│   │   ├── models/   # Domain structs & category constants
│   │   ├── db/       # SQLite WAL engine, schema loader, BatchWriter funnel
│   │   ├── scanner/  # Mutex/cond dirQueue walker, stat_t extractor, ClassifyPath
│   │   ├── dedup/    # Size → 4 KiB partial hash → streaming SHA-256
│   │   ├── stale/    # Exponential decay staleness scoring
│   │   ├── ml/       # Linear, Poly2, Holt damped-trend, statfs, recommendations
│   │   ├── action/   # Safety gates, XDG Trash (.trashinfo), restore, audit log
│   │   └── api/      # HTTP-over-Unix-socket server (+ opt-in --tcp dev flag)
│   └── go.mod
├── desktop/          # Cross-distro Fyne v2 native desktop UI (UDS client)
├── integrations/     # Nautilus, Dolphin, Thunar & XDG .desktop hooks
├── shared/schema.sql # Canonical SQLite schema (loaded directly by db.Open)
├── data/             # Runtime SQLite DB (optimizer.db, gitignored)
├── gui/              # Legacy Wails frontend (kept for reference only)
├── docs/             # Technical documentation
└── start.sh          # Launches Go UDS daemon + Fyne desktop app
```

---

## 3. Core Architectural Decisions

### 3.1 Single-Writer SQLite Funnel
SQLite WAL mode supports concurrent readers alongside **one** writer. All file metadata writes funnel through a buffered channel (`chan models.FileMetadata`) into a single `BatchWriter` goroutine committing every `500` items or `50ms`. All external clients (Fyne UI, CLI/hooks, debug curl) communicate over the daemon API rather than opening `optimizer.db` directly for writes.

### 3.2 Pure-Go ML (Replacing Python)
The previous Python layer (`python-layer/`) was removed. Growth forecasting, holdout evaluation, `syscall.Statfs` capacity projection, and rule-based cleanup recommendations live in `go-core/internal/ml/` using only the Go standard library — eliminating IPC overhead, Python runtime dependencies, and cross-language schema drift.

### 3.3 HTTP-over-Unix-Socket Transport
By default the daemon listens on `$XDG_RUNTIME_DIR/dentry.sock` with mode `0600` instead of TCP `:8080`:
- Browsers cannot connect to a Unix domain socket (eliminates CORS/CSRF exposure).
- No TCP port collisions across local services.
- Still speaks standard HTTP/JSON, so `curl --unix-socket ...` and Go `httptest` work cleanly.
- Optional `--tcp 127.0.0.1:8080` flag is available strictly for local development debugging.

### 3.4 Cross-Distro Native UI (Fyne v2) + Thin File-Manager Hooks
- **Primary UI (`desktop/`)**: Pure-Go **Fyne v2** app rendering consistently across GNOME, KDE, and XFCE without `webkit2gtk-4.0`/`4.1` ABI breakage.
- **File-manager integration (`integrations/`)**: Thin right-click scripts/service menus launch `dentry-desktop --scan <dir>` instead of embedding full UIs inside individual file managers.
- *(See [08. Frontend Design Audit for Fyne](08-frontend-design-audit-for-fyne.md) for the planned UI polish roadmap.)*

### 3.5 Safety & Audit Model
- **Root-anchored classification**: OS protected roots (`/usr/`, `/bin/`, `/sbin/`, `/lib/`, `/etc/`, `/boot/`, `/sys/`, `/proc/`, `/dev/`, `/opt/`) use `strings.HasPrefix` so user paths like `/home/user/venv/bin/` stay classified as `user`.
- **No automatic deletion**: Every mutation requires explicit user confirmation and mode (`trash` or `permanent`).
- **Pre-mutation verification**: `lstat` verifies regular file, non-symlink, matching `inode`, `dev`, and `size`.
- **Immutable audit log**: `permanent` actions are logged once `os.Remove` succeeds; `trash` restores mark `status = 'restored'` and set `restored_at` instead of deleting history rows.
