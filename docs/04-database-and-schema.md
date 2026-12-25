# 04 — Database & Schema Specification

This document describes the SQLite engine configuration and canonical schema defined in [`shared/schema.sql`](file:///home/blazex/Documents/git/storage-optimizer/shared/schema.sql).

`db.Open(dbPath, schemaPath)` initializes the base tables, applies idempotent column migrations for older databases (failing loudly on real SQLite errors), and executes `schema.sql` directly so there is one source of truth.

---

## 1. SQLite Engine Configuration

```sql
PRAGMA journal_mode = WAL;         -- Concurrent readers while writing
PRAGMA busy_timeout = 5000;        -- Wait up to 5s on lock contention
PRAGMA synchronous = NORMAL;       -- WAL-safe performance tuning
PRAGMA cache_size = -64000;        -- 64 MiB page cache in RAM
PRAGMA foreign_keys = ON;          -- Referential integrity
PRAGMA temp_store = MEMORY;        -- RAM-backed temp tables & sorting
```

Connection pool: `MaxOpenConns = 10`, `MaxIdleConns = 5`, `ConnMaxLifetime = 1h`. Access is coordinated by an internal `sync.RWMutex` (`d.mu`); locked helpers prevent recursive `RLock()` deadlocks.

---

## 2. Table Specifications

### 2.1 `files`

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `INTEGER` | `PRIMARY KEY AUTOINCREMENT` | Unique file record ID |
| `path` | `TEXT` | `NOT NULL UNIQUE` | Canonical absolute path |
| `size` | `INTEGER` | `NOT NULL` | File size in bytes |
| `mtime` | `INTEGER` | `NOT NULL` | Last modified timestamp (Unix seconds) |
| `atime` | `INTEGER` | `NULLABLE` | Last accessed timestamp (Unix seconds) |
| `inode` | `INTEGER` | `NULLABLE` | POSIX Inode number |
| `dev` | `INTEGER` | `DEFAULT 0` | POSIX device ID (disambiguates inodes across mounts) |
| `extension` | `TEXT` | `NULLABLE` | Lowercase file extension (e.g. `.log`, `.mp4`) |
| `content_hash` | `TEXT` | `NULLABLE` | SHA-256 hex digest (Pass 2) |
| `duplicate_group_id` | `TEXT` | `NULLABLE` | Precomputed duplicate cluster ID |
| `parent_path` | `TEXT` | `NULLABLE` | Immediate parent dir for fast tree browsing |
| `staleness_score` | `REAL` | `NULLABLE` | Inactivity score `[0.0, 1.0]` |
| `is_system` | `INTEGER` | `DEFAULT 0` | `1` for OS hierarchy files, `0` for user files |
| `category` | `TEXT` | `DEFAULT 'user'` | `user`, `system_protected`, `system_log`, `system_cache`, `crash_dump`, `temp` |
| `last_scanned_at` | `INTEGER` | `NOT NULL` | Timestamp of most recent scan seeing this file |

### 2.2 `scan_snapshots`

Time-series input for pure-Go forecasting (`internal/ml/`).

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `INTEGER` | `PRIMARY KEY AUTOINCREMENT` | Snapshot sequence ID |
| `scanned_at` | `INTEGER` | `NOT NULL` | Scan completion timestamp (Unix seconds) |
| `root_path` | `TEXT` | `NOT NULL` | Target root directory scanned |
| `total_files` | `INTEGER` | `NULLABLE` | Regular files indexed |
| `total_bytes` | `INTEGER` | `NULLABLE` | Total bytes indexed |

### 2.3 `actions_log`

Immutable audit trail for cleanup actions. Rows are **never deleted** on restore; instead `status` flips to `'restored'` with `restored_at`.

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `INTEGER` | `PRIMARY KEY AUTOINCREMENT` | Action record ID |
| `file_path` | `TEXT` | `NOT NULL` | Original absolute path |
| `action_mode` | `TEXT` | `NOT NULL` | `'trash'` or `'permanent'` |
| `trashed_to_path` | `TEXT` | `NULLABLE` | Destination in XDG Trash (`NULL` for permanent) |
| `file_size` | `INTEGER` | `NULLABLE` | Size of file in bytes |
| `status` | `TEXT` | `DEFAULT 'completed'` | `'completed'` or `'restored'` |
| `performed_at` | `INTEGER` | `NOT NULL` | Execution timestamp (Unix seconds) |
| `restored_at` | `INTEGER` | `NULLABLE` | Restoration timestamp (Unix seconds) |

---

## 3. Indexes

```sql
CREATE INDEX IF NOT EXISTS idx_files_size ON files(size);
CREATE INDEX IF NOT EXISTS idx_files_hash ON files(content_hash);
CREATE INDEX IF NOT EXISTS idx_files_dup_group ON files(duplicate_group_id);
CREATE INDEX IF NOT EXISTS idx_files_parent ON files(parent_path);
CREATE INDEX IF NOT EXISTS idx_files_mtime ON files(mtime);
CREATE INDEX IF NOT EXISTS idx_files_staleness ON files(staleness_score);
CREATE INDEX IF NOT EXISTS idx_files_category ON files(category);
CREATE INDEX IF NOT EXISTS idx_files_dup_ext ON files(duplicate_group_id, extension);
CREATE INDEX IF NOT EXISTS idx_files_stale_score_ext ON files(staleness_score, extension);
CREATE INDEX IF NOT EXISTS idx_snapshots_scanned_at ON scan_snapshots(scanned_at);
CREATE INDEX IF NOT EXISTS idx_snapshots_root ON scan_snapshots(root_path);
CREATE INDEX IF NOT EXISTS idx_actions_performed_at ON actions_log(performed_at);
```

---

## 4. Key Query Patterns

- **Hardlink-aware duplicate waste** (used consistently in both `GetStorageStats` and `GetDuplicateGroupsPaginated`):
  ```sql
  SELECT COUNT(*), COALESCE(SUM(CASE WHEN wasted > 0 THEN wasted ELSE 0 END), 0), COALESCE(SUM(copies), 0)
  FROM (
      SELECT (COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) - 1) * size AS wasted,
             COUNT(*) AS copies
      FROM files
      WHERE duplicate_group_id IS NOT NULL AND duplicate_group_id != ''
      GROUP BY duplicate_group_id, size
  );
  ```
- **Newest snapshots chronologically** (`GetSnapshots` / `GetSnapshotsByRoot`): queries `ORDER BY scanned_at DESC, id DESC LIMIT ?` in a subquery and orders the outer result `ASC` so the chart always receives the latest N points in time order.
- **Wildcard-safe prefix matching**: `PruneDeletedFiles`, `GetSnapshotsByRoot`, and `BrowseDirectory` escape `\`, `%`, and `_` and pass `ESCAPE '\'` to `LIKE`.
- **Aligned staleness threshold**: `GetStorageStats` and `/api/v1/files/stale` both default to `min_score >= 0.05` and `days = 30`.
