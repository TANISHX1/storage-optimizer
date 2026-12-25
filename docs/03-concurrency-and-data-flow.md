# 03 — Concurrency & Data Flow

This document details the goroutine lifecycle, queue design, backpressure, incremental synchronization, and multi-pass deduplication pipeline in `go-core/`.

---

## 1. Scanner Concurrency Model (`internal/scanner`)

The scanner uses a **Bounded Worker Pool** backed by a mutex/`sync.Cond` **`dirQueue`** instead of a fixed-capacity self-feeding channel:

```text
                    ┌───────────────────────┐
                    │   Root Path Enqueued  │
                    └───────────┬───────────┘
                                ▼
                  ┌───────────────────────────┐
                  │  dirQueue (slice + Cond)  │
                  │  unbounded; zero self-    │
                  │  deadlock on deep trees   │
                  └─────────────┬─────────────┘
                                │
          ┌─────────────────────┼─────────────────────┐
          ▼                     ▼                     ▼
   ┌──────────────┐      ┌──────────────┐      ┌──────────────┐
   │ Worker #1    │      │ Worker #2    │      │ Worker #N    │
   └──────┬───────┘      └──────┬───────┘      └──────┬───────┘
          │                     │                     │
          ├─► Discovered Subdirs ┴─► q.doneAndPush(subdirs, &active)
          │
          └─► Regular Files (os.Lstat + Stat_t + ClassifyPath)
                                │
                                ▼
                  ┌───────────────────────────┐
                  │ metaChan (Backpressure)   │
                  │ chan FileMetadata (4096)  │
                  └─────────────┬─────────────┘
                                ▼
                  ┌───────────────────────────┐
                  │ DB BatchWriter Goroutine  │ (500 rows / 50ms)
                  └─────────────┬─────────────┘
                                ▼
                  ┌───────────────────────────┐
                  │   SQLite WAL Database     │
                  └─────────────┬─────────────┘
                                ▼ (Post-Scan)
                  ┌───────────────────────────┐
                  │   PruneDeletedFiles()     │ (lstat outside DB lock)
                  └───────────────────────────┘
```

### Deadlock-Free Termination
Earlier designs used a fixed-size `dirChan` (`cap: 10000`) where workers could all block sending subdirectories back into the same channel on wide/deep trees. `dirQueue` eliminates that completely:
1. `q.pop()` blocks on `sync.Cond.Wait()` when `items` is empty, exiting cleanly when `active == 0 && len(items) == 0` or `ctx` is canceled.
2. Each worker collects discovered subdirectories locally in a slice while scanning a single directory.
3. `q.doneAndPush(subdirs, &active)` appends all discovered subdirs, decrements `active`, and either closes the queue + broadcasts completion or wakes waiting workers.
4. `context.AfterFunc` broadcasts immediately on `SIGINT`/`SIGTERM` or daemon shutdown.

---

## 2. Channel Backpressure & Graceful Flush

- `metaChan` has a bounded capacity of `4096`. If SQLite writes spike, workers naturally block on `metaChan <- meta` — applying upstream backpressure with flat RAM usage.
- On channel close or context cancellation, `BatchWriter` flushes remaining buffered rows using a **fresh 10-second timeout context**, ensuring in-flight metadata is not lost during graceful shutdown.
- Write errors sent to `errChan` are drained and logged by dedicated reader goroutines in both the CLI and daemon.

---

## 3. Incremental Re-Scanning & Lock-Friendly Pruning

```text
[Incoming FileMetadata]
          │
          ▼
   [UPSERT in SQLite] ─── Did (mtime, size) change? ───┐
          │                                            │
          ├─► NO  → Keep content_hash,                 ├─► YES → Reset content_hash = NULL,
          │         duplicate_group_id,                │         duplicate_group_id = NULL,
          │         staleness_score;                   │         staleness_score = NULL (if mtime changed)
          │         update last_scanned_at             │
```

### Post-Scan Deletion Reconciliation (`PruneDeletedFiles`)
1. Under `RLock`, query `(id, path)` where `(path = ? OR path LIKE ? ESCAPE '\') AND last_scanned_at < ?`.
2. Release the DB lock before running `os.Lstat(path)` on candidates (prevents stalling concurrent API reads).
3. Collect paths returning `os.IsNotExist` and delete them inside a single write transaction.

---

## 4. Multi-Pass Duplicate Detection Pipeline (`internal/dedup`)

```text
  [All Indexed Files]
          │
          ▼
  Pass 1: SQL Size-Bucket Filter
  SELECT ... WHERE size > 0 AND size IN (
      SELECT size FROM files WHERE size > 0 GROUP BY size HAVING COUNT(*) > 1
  )
          │ (eliminates unique-sized files with zero file I/O)
          ▼
  Pass 1.5: 4 KiB Partial-Hash Pre-Filter
  • Bounded worker pool + bounded channels (cap: 1024)
  • io.LimitReader(f, 4096) → SHA-256
  • Groups by (size, partialHash); discards singletons
          │
          ▼
  Pass 2: Full Streaming SHA-256 Hashing
  • Fixed 64 KiB reusable buffer per worker (io.CopyBuffer)
  • Batch updates content_hash every 500 rows / 50ms
          │
          ▼
  Pass 3: Atomic Cluster Assignment (AssignDuplicateGroups)
  • Single transaction populates duplicate_group_id via temp table on (content_hash, size)
          │
          ▼
  Hardlink-Aware Aggregation
  • Wasted bytes = (COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) - 1) * size
```
