# 02 — Systems Programming & Linux Internals

This document details the low-level operating system mechanics, Linux kernel interfaces, FreeDesktop XDG specifications, and VFS concepts used by the Go systems core.

---

## 1. Directory Traversal: `os.Lstat` vs `os.Stat`

When traversing a Linux filesystem tree, choosing the right stat syscall is critical for correctness and security:

```
                  ┌──────────────────────┐
                  │ Target Path / Entry  │
                  └──────────┬───────────┘
                             │
            ┌────────────────┴────────────────┐
            ▼                                 ▼
   ┌─────────────────┐               ┌─────────────────┐
   │    os.Stat()    │               │   os.Lstat()    │
   └────────┬────────┘               └────────┬────────┘
            │                                 │
     Dereferences Symlink             Inspects Inode Directly
     (Follows Pointer Target)         (Does NOT Dereference)
            │                                 │
   ⚠️ Risk: Circular Symlinks         ✅ Safe: Detects Symlinks
   lead to Infinite Loops & OOM       via (mode & ModeSymlink != 0)
```

- **`os.Stat(path)`**: Executes the `stat()` syscall. If `path` is a symbolic link, the Linux kernel resolves the target recursively until the final destination is reached. If user folders contain circular links (`dirA/link -> dirA`), recursive scanners become trapped in infinite loops.
- **`os.Lstat(path)`**: Executes the `lstat()` syscall. If `path` is a symbolic link, `lstat` returns information about the link file itself, without following it.
- **Our Implementation**: We invoke `os.Lstat()` on every directory entry. If `info.Mode() & os.ModeSymlink != 0`, we skip traversal, protecting against symlink race conditions and loops.

---

## 2. Inode Extraction & Hardlink Deduplication via `syscall.Stat_t`

Go's standard `os.FileInfo` interface is designed to be cross-platform, hiding OS-specific fields. However, on Linux systems, the underlying implementation exposes POSIX `struct stat` via the `Sys()` method.

```go
if stat, ok := info.Sys().(*syscall.Stat_t); ok {
    inode = uint64(stat.Ino)
    dev = uint64(stat.Dev)
    atime = time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
    mtime = time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec)
}
```

### Inodes (`stat.Ino`), Device IDs (`stat.Dev`) & Hardlink Detection
- An Inode describes a physical filesystem object on a specific device (`stat.Dev`).
- **Hardlinks**: Multiple file paths on the same device sharing the same Inode point to identical physical disk blocks.
- **Deduplication & Safety**: Duplicate wasted-byte calculations use `COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) - 1`, and pre-action checks verify both `inode` and `dev` to prevent cross-filesystem inode collisions.

### Access Time (`atime`) vs Modification Time (`mtime`)
- **`mtime` (`stat.Mtim`)**: Last content modification (`write()`, `truncate()`).
- **`atime` (`stat.Atim`)**: Last read (`read()`, `execve()`).
- **Linux `relatime` Mount Option**: Modern Linux kernels only update `atime` if older than `mtime` or once per 24h. The staleness engine computes `effectiveAgeDays = 0.70*mtimeAge + 0.30*atimeAge`.

### Real Partition Capacity (`syscall.Statfs`)
`internal/ml/disk.go` calls `statfs(2)` directly to obtain actual total, free, available, and used partition bytes rather than relying on hardcoded capacity estimates.

---

## 3. System Storage Classification & OS Safety

Linux organizes system-level data across well-defined root hierarchies. During directory traversal, every path is parsed and classified into one of 6 core categories:

| Category | Typical Linux Paths | Nature & Lifecycle | Safety Rule |
| :--- | :--- | :--- | :--- |
| `system_protected` | `/usr/`, `/bin/`, `/sbin/`, `/lib/`, `/etc/`, `/boot/`, `/sys/`, `/proc/`, `/dev/`, `/opt/`, `/var/`* | Critical operating system binaries and configuration | **Strictly protected**: Staleness weight = `0.01`, deletion blocked. |
| `system_log` | `/var/log/`, `*.log`, `*.log.*` | Diagnostic logs and rotated archives | **Cleanup candidate**: Staleness weight = `1.35`. |
| `crash_dump` | `/var/crash/`, `/var/lib/systemd/coredump/`, `*.core`, `*.dmp`, `*.crash` | Application crash memory dumps | **High-value cleanup**: Staleness weight = `1.40`. |
| `temp` | `/tmp/`, `/var/tmp/`, `*.tmp`, `*.temp` | Ephemeral scratch files | **High-value cleanup**: Staleness weight = `1.30`. |
| `system_cache` | `/var/cache/`, `/var/spool/` | System package & spool caches | **Moderate cleanup**: Staleness weight = `1.10`. |
| `user` | `/home/...`, project dirs (even `venv/bin/`, `src/lib/`) | User documents, repos, personal media | Standard decay (`1.00`, code `0.50`, deps `0.25`, config/dot `0.10–0.15`, VCS `0.05`). |

*\*OS prefixes are checked with `strings.HasPrefix` on cleaned paths, never `strings.Contains`, so user projects containing `/bin/`, `/lib/`, or `/etc/` remain `user`.*

---

## 4. Avoiding File Descriptor Exhaustion (`EMFILE`)

Every open file or directory in Linux consumes an OS File Descriptor (FD). Linux enforces a per-process limit (`ulimit -n`, typically 1024).

- **Unbounded Recursion**: Spawning a new goroutine for every directory opens thousands of FDs simultaneously, crashing with `EMFILE: too many open files`.
- **Bounded Pool**: Our scanner maintains a fixed pool of worker goroutines (`runtime.NumCPU()` by default) fed by a mutex/cond-backed `dirQueue`. Each worker opens a directory, calls `Readdirnames(-1)`, closes the FD immediately, and appends child directories back to the queue without blocking. Peak open file descriptors never exceed $O(\text{workers})$.

---

## 5. Streaming SHA-256 Hashing & Memory Bounded I/O

Computing cryptographic hashes for multi-gigabyte files (e.g. 10 GB videos, ISOs, virtual disks) must never load full or partial files into main memory (RAM):

```
[Large File on Disk (e.g., 10 GB)]
               │
               ▼ (Reads 64 KB Chunks into RAM)
 ┌───────────────────────────┐
 │   Fixed 64 KB RAM Buffer  │  <-- Constant Memory Overhead per Worker
 └─────────────┬─────────────┘
               │
               ▼ (Feeds into SHA-256 Compression Engine)
 ┌───────────────────────────┐
 │  SHA-256 Engine Loop      │  <-- Ingests 64-byte (512-bit) sub-blocks
 │  (Hardware Accelerated)   │      Continually updates internal state registers
 └─────────────┬─────────────┘
               │
               ▼ (Buffer re-used for next 64 KB chunk until EOF)
 ┌───────────────────────────┐
 │  Final Hex Digest         │  <-- Single 64-character hex string (256 bits)
 └───────────────────────────┘
```

### Detailed Mechanics:
1. **Bounded 64 KB Buffer**: Each worker allocates exactly one 64 KB byte buffer.
2. **Streaming Execution**: `io.CopyBuffer(hasher, file, buf)` reads 64 KB from disk, passes it to `hasher.Write()`, and immediately overwrites the buffer with the next chunk.
3. **Internal SHA-256 64-Byte Block Processing**: Inside the crypto library, data is consumed in 64-byte blocks (512 bits) to update the 256-bit internal state registers.
4. **Collision Resistance**: SHA-256 incorporates exact byte sequences and data length. Different byte counts mathematically cannot generate identical hashes.
5. **Universal Format Support**: All files (audio, video, archives, images, text) are processed identically as binary raw byte streams.

---

## 6. Linux Native Trash Integration (FreeDesktop.org XDG Spec)

To ensure deleted files appear in the user's native Linux desktop trash bin (GNOME Nautilus, KDE Dolphin, Ubuntu Trash), the system adheres to the FreeDesktop.org Trash Specification:

```
~/.local/share/Trash/
├── files/                      <-- Physical file relocated here
│   └── document.pdf
└── info/                       <-- FreeDesktop metadata descriptor
    └── document.pdf.trashinfo
```

### Format of `.trashinfo` File:
Each path segment is URL-escaped (preserving `/`) per the FreeDesktop.org specification so paths containing spaces, `#`, `%`, or non-ASCII characters remain valid in Nautilus/Dolphin/Thunar:
```ini
[Trash Info]
Path=/home/user/Documents/my%20document.pdf
DeletionDate=2026-08-14T22:30:00
```
On cross-device moves (`EXDEV`), `action.go` falls back to streaming 64 KiB copy + `fsync` + remove, deleting any partial destination file on failure.
