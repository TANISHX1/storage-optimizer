# 07 — Go Core Modules Guide

Concise module-by-module reference matching the current implementation in [`go-core/`](file:///home/blazex/Documents/git/storage-optimizer/go-core).

---

## Package Map

| Package | Responsibility | Tests |
| :--- | :--- | :--- |
| `internal/models` | Shared structs, `FileCategory` enum, DTOs, `DiskUsage` | — |
| `internal/scanner` | Mutex/cond `dirQueue` walker, `os.Lstat`, `syscall.Stat_t` (`Ino`/`Dev`/`Atim`/`Mtim`), root-anchored `ClassifyPath` | `scanner_test.go` |
| `internal/db` | SQLite WAL pool, `PRAGMA user_version = 2` migrations, `dirs` + `duplicate_groups`, `BatchWriter` funnel, generation-versioned summary cache (`cache.go`) | `db_test.go` |
| `internal/dedup` | Multi-pass dedup: SQL size filter → 4 KiB partial hash → streaming 64 KiB SHA-256 → atomic `AssignDuplicateGroups` | `dedup_test.go` |
| `internal/stale` | Exponential decay staleness scoring (`0.70*mtime + 0.30*atime`) + category/path weights | `stale_test.go` |
| `internal/ml` | Pure-Go Linear / Poly2 / Holt damped-trend forecasting, holdout selection, `syscall.Statfs`, recommendations | `ml_test.go` |
| `internal/action` | Root/category blocks, `inode`/`dev`/`size` pre-check, XDG Trash (per-segment escaped `.trashinfo`), `EXDEV` safe copy, immutable restore | `action_test.go` |
| `internal/api` | HTTP-over-UDS server (`0600`), opt-in `--tcp`, body limits, root-scoped `/browse`, ML endpoints | `api_test.go` |
| `cmd/storage-optimizer` | CLI router (`scan`, `duplicates`, `stale`, `snapshots`, `forecast`, `analysis`, `serve`, `delete`, `restore`, `actions`) | — |

---

## 1. `internal/models`

Key entities (exact fields in [`models.go`](file:///home/blazex/Documents/git/storage-optimizer/go-core/internal/models/models.go)):
- **`FileCategory`**: `user`, `system_protected`, `system_log`, `system_cache`, `crash_dump`, `temp`.
- **`FileMetadata`**: `ID`, `Path`, `Size`, `Mtime`, `Atime`, `Inode`, `Dev`, `Extension`, `ContentHash`, `DuplicateGroupID`, `ParentPath`, `StalenessScore`, `IsSystem`, `Category`, `IsHardlink`, `LastScannedAt`.
- **`ActionLog`**: `ID`, `FilePath`, `ActionMode` (`trash` / `permanent`), `TrashedToPath`, `FileSize`, `Status` (`completed` / `restored`), `PerformedAt`, `RestoredAt`.
- **`ScanSnapshot`**: `ID`, `ScannedAt`, `RootPath`, `TotalFiles`, `TotalBytes`.
- **`DiskUsage`**: `Path`, `TotalBytes`, `FreeBytes`, `AvailBytes`, `UsedBytes`, `UsedPercent`.

---

## 2. `internal/scanner`

- Uses `dirQueue` (`sync.Mutex` + `sync.Cond` slice) so workers never deadlock on wide/deep trees.
- Uses `os.Lstat` to skip symlinks and extracts `Ino`, `Dev`, `Atim`, `Mtim` from `*syscall.Stat_t`.
- `ClassifyPath(path, ext)` anchors OS hierarchy checks with `strings.HasPrefix` so `/home/alice/venv/bin/` and `/home/alice/src/lib/` are classified as `user`, not `system_protected`.

---

## 3. `internal/db`

- `Open(dbPath, schemaPath)` applies WAL PRAGMAs, runs versioned `runMigrations()` via `PRAGMA user_version = 2` (skipping repeated backfills so normal startup is `~5–7 ms`), and executes `shared/schema.sql`.
- Normalizes repeated `parent_path` strings into `dirs(id, path)` + `files.dir_id`, drops dead indexes (`idx_files_dup_ext`, `idx_files_stale_score_ext`, `idx_files_parent`), and maintains a materialized `duplicate_groups` summary table (rebuilt in `AssignDuplicateGroups()`, incrementally updated in `DeleteFileByID()`).
- [`cache.go`](file:///home/blazex/Documents/git/storage-optimizer/go-core/internal/db/cache.go) caches `GetStorageStats()`, `GetDuplicateBreakdown()`, and `GetStaleBreakdown()` keyed by an atomic generation counter bumped at every write commit point, with defensive copies and a debounced (`150ms`) `StartCacheWarmer(ctx)` run by the daemon.
- `BatchWriter(ctx, inChan, 500, 50ms, errChan)` funnels all writes into one goroutine; on cancel/close it flushes with a fresh 10s context so no buffered rows are dropped.
- `PruneDeletedFiles()` queries candidates under `RLock`, runs `os.Lstat` **outside** any lock, then deletes missing rows inside one transaction.
- `GetStorageStats()` uses `getCategoryBreakdownLocked()` (no recursive `RLock()` deadlock) and reads totals directly from `duplicate_groups`.
- `GetSnapshots()` / `GetSnapshotsByRoot()` return the **newest** N snapshots ordered chronologically.
- `BrowseDirectory()` joins `dirs` using a B-tree range scan (`d.path >= ? AND d.path < ?`).

---

## 4. `internal/dedup`

1. **Pass 1**: SQL `GROUP BY size HAVING COUNT(*) > 1` (`size > 0`).
2. **Pass 1.5**: Concurrent 4 KiB partial SHA-256 (`io.LimitReader(f, 4096)`) over bounded `1024`-capacity channels.
3. **Pass 2**: Concurrent full streaming SHA-256 with reusable 64 KiB buffer per worker (`io.CopyBuffer`).
4. **Pass 3**: Atomic `AssignDuplicateGroups()` transaction using a temp table on `(content_hash, size)`.

---

## 5. `internal/stale`

Exact formula in [`stale.go`](file:///home/blazex/Documents/git/storage-optimizer/go-core/internal/stale/stale.go):

$$\text{effectiveAgeDays} = 0.70 \cdot t_{\text{mtime}} + 0.30 \cdot t_{\text{atime}}$$
$$\text{Score} = \text{Clamp}\big((1 - e^{-\text{effectiveAgeDays}/180}) \cdot W,\; 0.0,\; 1.0\big)$$

Weights `W`:
- `system_protected`: `0.01`
- `crash_dump`: `1.40` | `system_log`: `1.35` | `temp`: `1.30` | `system_cache`: `1.10`
- `.git`/`.svn`/`.hg`: `0.05` | `.config`/`.local`/`.ssh`/`.gnupg`: `0.10` | dotfiles: `0.15`
- `node_modules`/`vendor`/`.cargo`/`.npm`/`site-packages`: `0.25`
- source code extensions: `0.50` | temp extensions (`.log`, `.tmp`, `.bak`, `.pyc`, etc.): `1.30` | default: `1.00`

---

## 6. `internal/ml`

Replaces the removed Python ML service using zero external dependencies:
- **`disk.go`**: `GetDiskUsage(path)` via `syscall.Statfs`.
- **`forecast.go`**: Evaluates `LinearModel` (OLS), `poly2Model` (3×3 normal equations + Gaussian elimination), and `holtDampedModel` (additive damped trend) on a holdout split strictly **per root** (`FilterValidSnapshots`), skipping invalid/non-finite models. Computes 95% confidence bounds (`±1.96 × RMSE`) and `warming_up` status when `<5` snapshots or `<2` days history.
- **`recommend.go`**: Rule-based prioritized recommendations + `Analyze()` combining `statfs`, stats, forecast, and capacity 90%/100% projections.

---

## 7. `internal/action`

- Blocks `CategorySystemProtected` and system root prefixes (`/bin`, `/sbin`, `/usr`, `/lib`, `/lib64`, `/etc`, `/boot`, `/opt`, `/sys`, `/proc`, `/dev`).
- Verifies regular file, non-symlink, and matching `inode`, `dev`, and `size` before mutating.
- **Trash mode**: Moves to `~/.local/share/Trash/files/` with collision suffixes and writes per-segment URL-escaped `.trashinfo` metadata to `~/.local/share/Trash/info/`. On `EXDEV`, falls back to streaming 64 KiB copy + `fsync` + remove, cleaning up partial destination files on error.
- **Permanent mode**: Calls `os.Remove()` first, then records the audit row only if deletion succeeded.
- **Restore**: Moves the file back, removes `.trashinfo`, marks `actions_log` with `status='restored'` and `restored_at` (history preserved), and re-indexes using `scanner.ClassifyPath`.

---

## 8. `internal/api` & `cmd/storage-optimizer`

- Listens on `$XDG_RUNTIME_DIR/dentry.sock` (`0600`) by default; refuses to clobber an active socket and removes the socket file on shutdown.
- Opt-in `--tcp` dev listener; no wildcard CORS; `1 MiB` request body cap; `loggingMiddleware` records HTTP status codes.
- Background scans run under the server shutdown context (`s.baseCtx`) and wait cleanly via `s.scanWg.Wait()`.
- Full endpoint list in [05. Daemon API & Integration Contract](05-api-and-python-gui-contract.md).
