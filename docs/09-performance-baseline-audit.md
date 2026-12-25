# 09 — Empirical Performance Baseline Audit

> **Purpose**: Real, measured baseline statistics collected **before** starting the Optimization & Systems Improvement Phase.  
> **Rule**: Every optimization should be chosen one at a time, re-measured with the same method, and compared against these exact numbers.  
> **Safety**: All read/API/scan benchmarks ran against isolated `/tmp/` copies or read-only URIs. Your live `data/optimizer.db` was **not** modified.

---

## 1. Test Environment

| Property | Measured Value |
| :--- | :--- |
| **Kernel / OS** | `Linux 7.2.8-100.fc43.x86_64` |
| **CPU** | AMD Ryzen 5 5600H (12 logical threads) |
| **RAM / Swap** | `14 GiB` RAM (`5.2 GiB` available) / `8.0 GiB` swap |
| **Disk / FS** | `/dev/nvme0n1p6`, **`btrfs`**, `70G` total, `55G` used (`82%`) |
| **Open FD Limit** | `ulimit -n = 524288` |
| **Go Toolchain** | `go1.26.8-X:nodwarf5 linux/amd64` |

---

## 2. Binaries, Linking & Unit Test Baseline

| Metric | `go-core/bin/dentry` | `desktop/bin/dentry-desktop` |
| :--- | :---: | :---: |
| **Binary Size** | **`13 MiB`** | **`32 MiB`** |
| **Shared Libraries (`ldd`)** | `3` (`libresolv`, `libc`, `ld-linux`) | `17` |
| **Unit Tests (`go test -count=1 ./...`)** | **All 7 tested pkgs pass in `~0.19s`** | No tests yet |

Package test durations: `scanner 77ms`, `db 43ms`, `api 34ms`, `action 13ms`, `dedup 13ms`, `stale 5ms`, `ml 4ms`.

---

## 3. Live SQLite Storage Profile (`data/optimizer.db`, read-only)

### 3.1 File Footprint & Fragmentation
| Artifact | Size | Notes |
| :--- | :---: | :--- |
| `optimizer.db` | **`158.86 MiB`** | `40,669` pages × `4,096 B` (`freelist_count = 0`, `auto_vacuum = 0`) |
| `optimizer.db-wal` | **`87.00 MiB`** | **55% of DB size** sitting uncheckpointed in WAL |
| `optimizer.db-shm` | `192 KiB` | Shared-memory WAL index |
| **Total on disk** | **`246 MiB`** | For `179,547` indexed rows |

### 3.2 Table vs. Index Space (`dbstat`)
| Object | Size (MiB) | Share of DB | Observation |
| :--- | :---: | :---: | :--- |
| `files` (table data) | `67.30` | `40.4%` | Actual row payload |
| `sqlite_autoindex_files_1` (`path UNIQUE`) | `26.20` | `15.7%` | Required for UPSERT |
| `idx_files_parent` | `22.26` | `13.4%` | Full path strings duplicated |
| `idx_files_dup_ext` | `10.01` | `6.0%` | **UNUSED by query planner** (see §5) |
| `idx_files_hash` | `9.48` | `5.7%` | Duplicate hashes |
| `idx_files_dup_group` | `9.17` | `5.5%` | Used by dup queries |
| `idx_files_stale_score_ext` | `4.13` | `2.5%` | **UNUSED by query planner** (see §5) |
| `idx_files_staleness` | `3.18` | `1.9%` | Used by stale queries |
| `idx_files_mtime` | `2.55` | `1.5%` | Single-column |
| `idx_files_category` | `2.52` | `1.5%` | Low cardinality (only 2 values here!) |
| `idx_files_size` | `2.03` | `1.2%` | Pass 1 & `total_stats` covering scan |
| **All Indexes Combined** | **`91.53 MiB`** | **`55.0%`** | **Indexes are 136% larger than the table itself!** |

### 3.3 Real Data Distributions (`179,547` rows, `10.25 GiB` indexed)
| Metric | Measured Value | Insight |
| :--- | :---: | :--- |
| Total files | `179,547` | `179,538` `user` / `9` `system_log` / **`0` `system_protected`** |
| Zero-byte files | `626` (`0.35%`) | Skipped by dedup |
| Distinct sizes `> 0` | `21,207` | Average `8.4` files per size bucket |
| Size-collision candidates (Pass 1) | **`168,461` (`93.8%`!)** | Pass 1 alone only eliminates **`6.2%`** (docs assumed 80–90%!) |
| Files hashed after Pass 1.5 (4 KiB) | `102,450` | Pass 1.5 eliminated **`66,011` (`39.2%`)** before full SHA-256 |
| Files in duplicate groups | `102,375` (`27,513` groups) | Only `75` hashed files are unique |
| Hardlink twins in dup groups | `3` | Caught cleanly by `DISTINCT inode` |
| Stale files (`>= 0.05`, `30d`) | `130,887` (`72.9%`) | Majority of indexed dev files are >30d untouched |
| Snapshots | `2` (`2` distinct roots) | `Downloads` (`96`), `Documents` (`179,451`) |
| **Non-UTF-8 path found** | `1+` row | Real filename failed Python UTF-8 decode (`parent_path` under `echo server/client_files/`) |

---

## 4. Daemon Startup, Memory (RSS) & UDS API Latencies

Measured against a consistent SQLite backup copy (`179,547` rows) in `/tmp/dentry-bench/`:

- **Daemon startup (`dentry serve` to socket ready)**: **`1,140.5 ms`**
- **CLI startup on 179k DB** (`dentry snapshots` just to read 2 rows!): **`891.0 ms`**
- **Daemon Idle RSS**: **`86.24 MiB`**
- **Daemon Post-GET-Benchmark RSS**: **`177.40 MiB`** *(read-only GETs doubled RSS!)*
- **CLI Scan Peak RSS** (`111,299` files): **`322.04 MiB`**
- **Desktop GUI RSS**: *Not measured headless — measure with `ps -o rss,comm -p $(pgrep dentry-desktop)` during a live desktop session.*

### UDS Endpoint Latency (15 warmed runs each, `179,547` rows)

| Endpoint | Status | Min | **P50** | P95 | Max | Payload |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `/api/v1/health` | 200 | 0.16 ms | **0.18 ms** | 0.28 ms | 0.42 ms | 127 B |
| `/api/v1/roots` | 200 | 0.19 ms | **0.21 ms** | 0.28 ms | 0.34 ms | 62 B |
| `/api/v1/actions/history?limit=50` | 200 | 0.21 ms | **0.26 ms** | 0.31 ms | 0.48 ms | 31 B |
| `/api/v1/forecast` | 200 | 0.23 ms | **0.26 ms** | 0.33 ms | 3.92 ms | 222 B |
| `/api/v1/snapshots?limit=50` | 200 | 0.22 ms | **0.32 ms** | 3.72 ms | 3.74 ms | 294 B |
| `/api/v1/files/browse?path=/home/blazex/Downloads` | 200 | 22.73 ms | **23.07 ms** | 23.72 ms | 26.94 ms | 12.3 KiB |
| `/api/v1/files/stale?days=30&min_score=0.05&page=1&limit=50` | 200 | 32.90 ms | **33.52 ms** | 33.91 ms | 38.96 ms | 25.2 KiB |
| `/api/v1/files/stale/breakdown` | 200 | 131.48 ms | **134.71 ms** | 137.69 ms | 142.20 ms | 940 B |
| `/api/v1/stats` | 200 | 247.97 ms | **251.02 ms** | 257.07 ms | 260.57 ms | 359 B |
| `/api/v1/analysis?days=30` | 200 | 250.05 ms | **253.84 ms** | 255.40 ms | 255.65 ms | 1.38 KiB |
| `/api/v1/files/duplicates/breakdown` | 200 | 303.67 ms | **315.69 ms** | 324.52 ms | 330.22 ms | 1.86 KiB |
| `/api/v1/files/duplicates?page=1&limit=50` | 200 | 307.45 ms | **318.86 ms** | 327.94 ms | 333.19 ms | **169.9 KiB** |

> **Total DB time on a single UI `Refresh`**: **`~1,310 ms`** (mostly recomputing the exact same `duplicate_group_id` `GROUP BY` + `COUNT(DISTINCT inode)` query **3–4 times**).

---

## 5. SQLite Query Plans (`EXPLAIN QUERY PLAN`, 179,547 rows)

| Query | Time | Key Plan Steps | Bottleneck |
| :--- | :---: | :--- | :--- |
| `total_stats` | `10.13 ms` | `SCAN files USING COVERING INDEX idx_files_size` | Fast |
| `stale_page_1` | **`0.20 ms`** | `SEARCH idx_files_staleness` + `TEMP B-TREE` | Very fast |
| `stale_count_30d` | `44.27 ms` | `SEARCH idx_files_staleness` | Table lookup for `mtime` & `size` |
| `category_breakdown` | `48.70 ms` | `SCAN idx_files_category` + `TEMP B-TREE` | Full index scan |
| `stale_breakdown_ext` | **`140.46 ms`** | `SEARCH idx_files_staleness` + `TEMP B-TREE GROUP BY/ORDER BY` | **`idx_files_stale_score_ext` NOT used!** |
| `browse_dirs_home` | **`204.95 ms`** | `SCAN files USING INDEX idx_files_parent` | **`LIKE` forces full scan** (no range bound!) |
| `dup_page_1` | **`266.43 ms`** | `SEARCH idx_files_dup_group` + **3× TEMP B-TREE** | `GROUP BY` + `count(DISTINCT)` + `ORDER BY` |
| `dup_stats_distinct` | **`271.20 ms`** | `SEARCH idx_files_dup_group` + **2× TEMP B-TREE** | Runs on both `/stats` AND `/analysis` |
| `dup_breakdown_ext` | **`306.51 ms`** | `SEARCH idx_files_dup_group` + **4× TEMP B-TREE** | **`idx_files_dup_ext` NOT used!** |
| `size_bucket_pass1` | **`486.31 ms`** | `SEARCH idx_files_size` + Bloom filter + `TEMP B-TREE` | Materializes `168,461` rows |
| `startup backfill dup check` | `29.15 ms` | Returns `75` unique-hashed files **every startup** | Triggers full `AssignDuplicateGroups` (~850–1,000 ms!) |

---

## 6. Worker-Scaling Scan Benchmark (`~/Documents/git`, `111,299` files, `2.19 GB`)

Flags passed **before** `<path>` (see §7 finding #6), warm cache, isolated `/tmp` DBs:

| Workers | `scan`-only time | Total wall (`scan`+DB+prune+stale+dedup) | Scan throughput | DB size |
| :---: | :---: | :---: | :---: | :---: |
| **`w = 1`** | **`2.206s`** | **`19.93s`** | **`50,460 f/s`** | `106.6 MiB` |
| **`w = 4`** | `2.271s` | `10.12s` | `49,009 f/s` | `106.0 MiB` |
| **`w = 8`** | `2.345s` | `9.63s` | `47,463 f/s` | `105.4 MiB` |
| **`w = 12`** | `2.351s` | **`9.23s`** | `47,349 f/s` | `105.5 MiB` |

**Key empirical lesson**:
- **Walking the filesystem (`scan`) is already super fast (~2.2–2.35s) and does NOT benefit from more workers** (12 workers is actually 6.5% slower than 1 worker on walk-only due to `dirQueue` mutex/cond contention + `metaChan` backpressure!).
- **Hashing (`dedup` Pass 1.5 + 2) IS what benefits from concurrency**: `w=1 → w=4` cuts total wall time in half (`19.93s → 10.12s`), and `w=4 → w=12` only saves `0.89s` (`~9%`).

---

## 7. Prioritized Bottlenecks (Menu for Step-by-Step Learning & Fixes)

Ranked by measured impact so you can pick **one at a time**:

1. **Startup penalty (`~1,140 ms` daemon, `~891 ms` CLI)**: `backfillMissingColumns()` matches the `75` unique-hashed rows (`duplicate_group_id IS NULL`) and re-runs `AssignDuplicateGroups()` on **every single launch**.
2. **Duplicate aggregation latency (`250–319 ms` × 3–4 per UI refresh = `~1.1s`)**: Repeated `GROUP BY` + `COUNT(DISTINCT inode)` + `ORDER BY` temp B-trees; could be cached/materialized in a tiny `duplicate_groups` summary table (instant `<1 ms` reads!).
3. **RSS spike (`86 → 177 MiB` on GETs, `322 MiB` on scan)**: `cache_size = -64000` (64 MiB **per connection** × `MaxOpenConns=10` = up to `640 MiB`!) + `stale.ComputeAndPersistScores` loads all `179k` rows into RAM at once.
4. **WAL bloat (`87 MiB` = 55% of DB) + dead indexes (`14.14 MiB` unused)**: No periodic `PRAGMA wal_checkpoint(TRUNCATE)`, and `idx_files_dup_ext` + `idx_files_stale_score_ext` aren't used by SQLite's planner.
5. **Slow `BrowseDirectory` (`205 ms` on `Documents/`)**: `LIKE '/path/%' ESCAPE '\'` forces full index scan (`SCAN idx_files_parent`) instead of a B-tree range bound (`>= '/path/' AND < '/path0'`).
6. **CLI flag parsing gotcha**: Go's `flag.FlagSet` silently ignores `--workers`/`--db`/`--schema` placed after `<path>` (e.g., `dentry scan /dir --workers 4`).
7. **Non-UTF-8 Linux filenames**: Real path bytes exist in `data/optimizer.db` that fail strict UTF-8 decoding (worth learning how Go/SQLite handle POSIX byte paths).
8. **Duplicate `GetStorageStats` on UI Refresh**: `desktop/main.go` calls both `/stats` (251 ms) and `/analysis` (254 ms, which embeds `stats`!), doubling work needlessly.

---

## 8. How to Re-Run Baseline Benchmarks

```bash
# Always pass CLI flags BEFORE <path> (until bottleneck #6 is fixed!)
./go-core/bin/dentry scan --workers 4 --db /tmp/bench.db --schema shared/schema.sql ~/Documents/git
rm -f /tmp/bench.db /tmp/bench.db-wal /tmp/bench.db-shm
```

---

## 9. Optimization Progress Log (Measured Results)

### Step 1 — `PRAGMA user_version` One-Time Migration
- Fixed infinite `backfillMissingColumns()` trigger caused by the `75` unique-hashed files legitimately having `duplicate_group_id = NULL`.
- **Result (`179,547`-row DB copy)**:
  - CLI `dentry snapshots`: `891.0 ms` → **`5.1 ms`** (**`175×`** faster)
  - Daemon `dentry serve` startup: `1,140.5 ms` → **`6.5 ms`** (**`175×`** faster)

### Step 2 — Schema v2 (Dead Indexes Dropped + `duplicate_groups` Summary Table + Normalized `dirs`)
- Dropped `idx_files_dup_ext`, `idx_files_stale_score_ext`, and `idx_files_parent`; normalized `parent_path` into `dirs(id, path)` + `files.dir_id`; added materialized `duplicate_groups` table; ran one-time `VACUUM` + `wal_checkpoint(TRUNCATE)`.
- **Result (`179,547`-row DB copy)**:
  - DB size: `158.86 MiB` *(+ `87 MiB` WAL)* → **`101.80 MiB`** *(`0 MiB` WAL)* (**`−57.06 MiB`, `−35.9%`**)
  - `files` table payload: `67.30 MiB` → **`44.24 MiB`** (`−34.3%`)
  - Directory index: `22.26 MiB` → **`1.87 MiB`** *(+ `dirs` `4.27 MiB`)*
  - `/api/v1/files/duplicates?page=1&limit=50`: `318.86 ms` → **`5.15 ms`** (**`62×`** faster)
  - `/api/v1/stats`: `251.02 ms` → **`61.93 ms`** (`4.1×`)
  - `/api/v1/analysis?days=30`: `253.84 ms` → **`62.96 ms`** (`4.0×`)
  - `/api/v1/files/duplicates/breakdown`: `315.69 ms` → **`210.41 ms`** (`1.5×`)
  - `/api/v1/files/stale/breakdown`: `134.71 ms` → **`104.76 ms`** (`1.3×`)

### Step 3 — Generation-Versioned In-Memory Summary Cache (`internal/db/cache.go`)
- Added atomic generation counter invalidated at every DB write commit point, defensive copies, stale-write rejection, and a debounced (`150ms`) background `StartCacheWarmer(ctx)` inside the daemon.
- **Result (`111,299`-row DB scanned from `~/Documents/git`; live `data/optimizer.db` was cleared earlier)**:
  - DB size vs. v0 scan of same `~/Documents/git`: `105.5 MiB` → **`75.89 MiB`** (`−28.1%`)
  - Daemon startup: **`6.95 ms`**
  - Idle RSS: **`10.34 MiB`** *(vs. `86.24 MiB` baseline)* | Post-GET RSS: **`77.45 MiB`** *(vs. `177.40 MiB` baseline)*
  - `/api/v1/stats`: `108.02 ms` cold → **`0.24 ms`** warm (**`455.7×`**)
  - `/api/v1/analysis?days=30`: `0.75 ms` cold → **`0.37 ms`** warm (**`2.0×`**)
  - `/api/v1/files/duplicates?page=1&limit=50`: `9.20 ms` cold → **`6.18 ms`** warm
  - `/api/v1/files/duplicates/breakdown`: `166.12 ms` cold → **`0.24 ms`** warm (**`683.1×`**)
  - `/api/v1/files/stale/breakdown`: `75.88 ms` cold → **`0.24 ms`** warm (**`321.9×`**)

### Remaining Candidates
- Tune SQLite `cache_size` / stream `stale.ComputeAndPersistScores` to lower scan peak RSS (`322 MiB`).
- Fix CLI flag parsing when flags appear after `<path>` (e.g., `dentry scan /dir --workers 4`).
- Handle non-UTF-8 Linux filenames gracefully.
