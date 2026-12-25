# 04 — Database & Schema Specification (v2)

Canonical schema: [`shared/schema.sql`](file:///home/blazex/Documents/git/storage-optimizer/shared/schema.sql).  
Version tracking: `PRAGMA user_version = 2` (managed by `runMigrations()` in [`db.go`](file:///home/blazex/Documents/git/storage-optimizer/go-core/internal/db/db.go)).

---

## 1. SQLite Engine Configuration

```sql
PRAGMA journal_mode = WAL;         -- Concurrent readers while writing
PRAGMA busy_timeout = 5000;        -- Wait up to 5s on lock contention
PRAGMA synchronous = NORMAL;       -- WAL-safe performance tuning
PRAGMA cache_size = -64000;        -- 64 MiB page cache per connection
PRAGMA foreign_keys = ON;          -- Referential integrity
PRAGMA temp_store = MEMORY;        -- RAM-backed temp tables & sorting
```

Connection pool: `MaxOpenConns = 10`, `MaxIdleConns = 5`, `ConnMaxLifetime = 1h`. Access is coordinated by `sync.RWMutex` (`d.mu`); locked helpers prevent recursive `RLock()` deadlocks.

---

## 2. Table Specifications

### 2.1 `dirs` (Normalized Parent Directories)
Replaces repeated `parent_path` text strings on `files` (`179,547` rows shared only `20,860` unique directories in the baseline dataset).

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `INTEGER` | `PRIMARY KEY AUTOINCREMENT` | Compact integer directory ID |
| `path` | `TEXT` | `NOT NULL UNIQUE` | Canonical directory path |

### 2.2 `files`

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
| `duplicate_group_id` | `TEXT` | `NULLABLE` | Precomputed duplicate cluster ID (`NULL` for unique files) |
| `dir_id` | `INTEGER` | `REFERENCES dirs(id)` | Foreign key to normalized `dirs` table |
| `staleness_score` | `REAL` | `NULLABLE` | Inactivity score `[0.0, 1.0]` |
| `is_system` | `INTEGER` | `DEFAULT 0` | `1` for OS hierarchy files, `0` for user files |
| `category` | `TEXT` | `DEFAULT 'user'` | `user`, `system_protected`, `system_log`, `system_cache`, `crash_dump`, `temp` |
| `last_scanned_at` | `INTEGER` | `NOT NULL` | Timestamp of most recent scan seeing this file |

### 2.3 `duplicate_groups` (Materialized Summary Table)
Rebuilt atomically inside `AssignDuplicateGroups()` and incrementally maintained in `DeleteFileByID()`.

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `content_hash` | `TEXT` | `NOT NULL` (PK) | Shared SHA-256 digest |
| `file_size` | `INTEGER` | `NOT NULL` (PK) | Shared byte size |
| `copy_count` | `INTEGER` | `NOT NULL` | Total file rows in group (`>= 2`) |
| `unique_inodes` | `INTEGER` | `NOT NULL` | Distinct physical inodes (hardlink-aware) |
| `wasted_bytes` | `INTEGER` | `NOT NULL` | `max(0, unique_inodes - 1) * file_size` |

### 2.4 `scan_snapshots`

| Column | Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `INTEGER` | `PRIMARY KEY AUTOINCREMENT` | Snapshot sequence ID |
| `scanned_at` | `INTEGER` | `NOT NULL` | Scan completion timestamp (Unix seconds) |
| `root_path` | `TEXT` | `NOT NULL` | Target root directory scanned |
| `total_files` | `INTEGER` | `NULLABLE` | Regular files indexed |
| `total_bytes` | `INTEGER` | `NULLABLE` | Total bytes indexed |

### 2.5 `actions_log`
Immutable audit trail. Rows are **never deleted** on restore; `status` updates to `'restored'` with `restored_at`.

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

## 3. Active Indexes

Dead indexes `idx_files_dup_ext`, `idx_files_stale_score_ext`, and legacy `idx_files_parent` were removed in schema **v2**.

```sql
CREATE INDEX IF NOT EXISTS idx_files_size ON files(size);
CREATE INDEX IF NOT EXISTS idx_files_hash ON files(content_hash);
CREATE INDEX IF NOT EXISTS idx_files_dup_group ON files(duplicate_group_id);
CREATE INDEX IF NOT EXISTS idx_files_dir_id ON files(dir_id);
CREATE INDEX IF NOT EXISTS idx_files_mtime ON files(mtime);
CREATE INDEX IF NOT EXISTS idx_files_staleness ON files(staleness_score);
CREATE INDEX IF NOT EXISTS idx_files_category ON files(category);
CREATE INDEX IF NOT EXISTS idx_dup_groups_wasted ON duplicate_groups(wasted_bytes DESC, file_size DESC);
CREATE INDEX IF NOT EXISTS idx_snapshots_scanned_at ON scan_snapshots(scanned_at);
CREATE INDEX IF NOT EXISTS idx_snapshots_root ON scan_snapshots(root_path);
CREATE INDEX IF NOT EXISTS idx_actions_performed_at ON actions_log(performed_at);
```

---

## 4. In-Memory Summary Cache (`internal/db/cache.go`)

- Atomic generation counter (`gen`) bumped automatically at every commit point (`UpsertFileBatch`, `PruneDeletedFiles`, `BatchUpdateContentHashes`, `AssignDuplicateGroups`, `BatchUpdateStalenessScores`, `DeleteFileByID`, `RecordSnapshot`).
- Caches `GetStorageStats()`, `GetDuplicateBreakdown()`, and `GetStaleBreakdown()` with defensive copies (safe against caller mutation) and stale-write rejection (refuses to commit a query result if `gen` changed mid-flight).
- Daemon calls `StartCacheWarmer(ctx)` to debounce (`150ms`) bursts of mutations into a single background refresh while keeping startup instant (`~6.9 ms`).
- See [09. Empirical Performance Baseline Audit](09-performance-baseline-audit.md) for measured cold vs. warm timings.
