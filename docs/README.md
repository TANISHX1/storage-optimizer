# Dentry — System Documentation

Technical reference and systems programming documentation for **Dentry — Intelligent Storage Optimizer (Linux)**.

---

## Documentation Index

| Document | Scope | Key Topics |
| :--- | :--- | :--- |
| [01. Architecture & Design](01-architecture-and-design.md) | System topology & key decisions | Pure-Go core, `internal/ml/`, HTTP-over-UDS, Fyne v2 desktop UI, file-manager hooks |
| [02. Systems Programming & Linux Internals](02-systems-programming-and-linux.md) | Kernel interfaces & VFS mechanics | `os.Lstat`, `syscall.Stat_t` (`Ino`/`Dev`/`Atim`/`Mtim`), `syscall.Statfs`, XDG Trash |
| [03. Concurrency & Data Flow](03-concurrency-and-data-flow.md) | Goroutines, backpressure & sync | `dirQueue` worker pool, `BatchWriter` funnel, incremental rescan, multi-pass dedup |
| [04. Database & Schema Specification](04-database-and-schema.md) | SQLite v2 contract & cache | `PRAGMA user_version = 2`, `dirs`, `duplicate_groups`, `cache.go` |
| [05. Daemon API & Integration Contract](05-api-and-python-gui-contract.md) | Unix-socket HTTP API contract | `$XDG_RUNTIME_DIR/dentry.sock`, opt-in `--tcp`, `/api/v1/*` endpoints & payloads |
| [06. Operations & CLI Reference](06-operations-and-cli.md) | Build, run, CLI & hooks | `start.sh`, `go-core` & `desktop` builds, CLI commands, `curl --unix-socket`, hooks |
| [07. Go Core Modules Guide](07-go-core-modules-guide.md) | Package-by-package code guide | `models`, `scanner`, `db`, `dedup`, `stale`, `action`, `ml`, `api`, `cmd` |
| [08. Frontend Design Audit for Fyne](08-frontend-design-audit-for-fyne.md) | Legacy `gui/` visual audit | Design tokens, UX flaws, gap table vs `desktop/`, Fyne widget blueprint |
| [09. Empirical Performance Baseline Audit](09-performance-baseline-audit.md) | Real measured benchmarks | DB/WAL/index footprint, query plans, UDS latency, worker scaling, bottlenecks |

### Reference & Study Files
- [Linux Disk Analyzer Internals Study Guide](linux_disk_analyzer_internals_study_guide.md) — background Linux concepts.
- [Project Analysis Score (Historical v2)](project_analysis_score.md) — earlier snapshot prior to the Go ML, UDS, and Fyne migration.

---

## Architecture Overview

```text
  File Managers (Nautilus / Dolphin / Thunar)
          │  right-click "Scan with Dentry"
          ▼
  Fyne v2 Desktop App (desktop/)          CLI (go-core/bin/dentry)
          │                                         │
          └──── HTTP over Unix Domain Socket ───────┘
                $XDG_RUNTIME_DIR/dentry.sock (0600)
                (opt-in --tcp for dev debugging)
                           │
                           ▼
             Go Systems Core (go-core/)
      ┌──────────────────────────────────────────┐
      │ • scanner  — dirQueue worker pool        │
      │ • dedup    — size → 4 KiB → SHA-256      │
      │ • stale    — mtime/atime decay scoring   │
      │ • ml       — linear/poly2/Holt + statfs  │
      │ • action   — XDG Trash + immutable audit │
      │ • db       — single-writer SQLite (WAL)  │
      └──────────────────────────────────────────┘
                           │
                           ▼
                  data/optimizer.db
```
