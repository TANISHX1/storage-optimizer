# How Linux Disk Analyzers Actually Work — A Study Guide

A practical breakdown of the real mechanics behind `du`, `ncdu`, `gdu`, `dust`,
Baobab, Filelight, and WizTree — written so you can reverse-engineer the ideas
into Dentry.

---

## 1. The Naive Baseline (what most people assume "scanning" means)

```
for each entry in readdir(path):
    if is_directory(entry):
        recurse(entry)
    else:
        size += stat(entry).st_size
```

This works, but every single file costs **at least two syscalls**: one `readdir()`
(or equivalent) to learn the name exists, and one `stat()` to learn its size/type.
On a directory tree with a few hundred thousand files, that's hundreds of thousands
of context switches into the kernel — this is the actual bottleneck, not disk I/O,
once the kernel's cache is warm (see Section 3). Every real fast tool exists to
reduce or batch these syscalls.

---

## 2. The Syscalls That Actually Matter

### `getdents64()` — the real syscall behind `readdir()`
`readdir()` in libc is a wrapper. The actual kernel syscall, `getdents64`, returns
a **batch** of directory entries in one call — potentially hundreds at once — into
a buffer you supply. This is already a huge win over calling something per-file;
one syscall gets you an entire directory's entry list.

**Study**: `man getdents64`, then look at glibc's `readdir()` implementation to see
how it wraps this.

### `d_type` — avoiding `stat()` entirely for the common case
Critically, the `dirent` struct returned by `getdents64` includes a `d_type` field
— on most Linux filesystems (ext4, XFS, btrfs) this tells you **whether an entry is
a file or directory without calling `stat()` at all**. A tool doing a first-pass
tree walk to build structure can skip a stat() call per entry entirely, only
stat()-ing when it actually needs the size. This is one of the single biggest speed
wins available and it's exactly why `ncdu` and `du` feel instant on directory
*structure* even before sizes are fully computed.

Caveat: on some filesystems/mount configurations `d_type` can come back as
`DT_UNKNOWN`, forcing a fallback `stat()` — worth handling gracefully, not assuming
it's always populated.

### `openat()` / `fstatat()` — avoiding full path re-resolution
Naive code that calls `stat("/home/user/docs/subdir/file.txt")` makes the kernel
walk the **entire path** from root every single time — resolving `/home`, then
`user`, then `docs`, then `subdir`, hitting the dentry cache each step. The
`*at()` family of syscalls (`openat`, `fstatat`, `unlinkat`) take a **directory file
descriptor** you already have open, plus a relative name — so the kernel only needs
to resolve one path segment relative to a directory it already has a handle on,
not re-walk the whole absolute path. This is a genuinely large win at scale and is
what serious tools use instead of naive absolute-path stat calls.

**Study**: `man 2 openat`, `man 2 fstatat`, and compare to `man 2 stat`.

### `FIEMAP` ioctl — real "how much disk space does this actually use"
For sparse files, hard links, and copy-on-write filesystems (btrfs), the *apparent*
size (`st_size`) can lie about actual disk consumption. `FIEMAP` (or the older
`FIBMAP`) ioctl lets you query a file's actual extent map — which blocks are really
allocated. Real disk-usage tools that report accurate space use this rather than
trusting `st_size` blindly. `st_blocks` from `stat()` (block count, not byte size)
is the simpler, more commonly used version of the same idea.

**Study**: `man 2 ioctl_fiemap`, and compare `st_size` vs `st_blocks * 512` on a
sparse file you create with `truncate -s 1G sparsefile`.

---

## 3. Why It's "Extremely Fast" — The Kernel Cache Is Doing Most of the Work

The dirty secret: the *first* scan of a huge directory tree is genuinely slow
(real disk I/O, real seeks). Every scan *after* that feels instant because Linux
caches aggressively at two levels:

- **Page cache** — recently read file/directory *data* stays in RAM.
- **Dentry cache (dcache) + inode cache** — the kernel keeps recently resolved
  filename→inode mappings and inode metadata in memory. This is the literal thing
  your project's name references. A warm dcache means `stat()` and path resolution
  barely touch the actual storage device at all — they're satisfied from RAM.

This is why `du` feels fast the second time you run it on the same directory, and
why disk analyzers often demo *impressively* fast on a repeat scan. If you want a
fair benchmark for your own tool, you need to **drop caches** first:
```
sudo sync; echo 3 | sudo tee /proc/sys/vm/drop_caches
```
Benchmarking against a warm cache will make your numbers look better than they are
in a real first-run scenario — worth knowing for your own honest benchmarking.

---

## 4. Concurrency Models Real Tools Use

- **`du` (GNU coreutils)** — mostly single-threaded, sequential recursive walk.
  Simple, correct, not optimized for parallelism — this is your performance floor
  to beat, not your target.
- **`ncdu`** — also single-threaded (C, ncurses UI), but extremely lean; its speed
  comes from minimal per-file overhead, not parallelism.
- **`gdu`** (Go) — explicitly **parallel directory walking** using goroutines, one
  of the closest real analogues to what you're already doing in Dentry's Go core.
  Worth reading its source directly since it's Go, same language, same problem.
  https://github.com/dundee/gdu
- **`dust`** (Rust) — uses the `jwalk` crate, a parallelized directory walker built
  on `rayon` (work-stealing thread pool). Good reference for the *pattern* even in
  a different language: a bounded thread pool pulling directory-walk work items off
  a shared queue, same idea as your worker pool.
- **Baobab (GNOME Disk Usage Analyzer)** — uses GIO/GVFS, threaded scanning off the
  UI thread so the interface stays responsive during a long scan — this is a UX
  lesson as much as a performance one: even a "slow" scan should never freeze
  the interface, which ties directly back to the frontend freezing issue you
  already fixed.
- **`io_uring`** (Linux 5.1+, the modern high-performance option) — an async I/O
  interface that lets you **submit a batch of syscalls (opens, stats, reads) at
  once and collect results later**, instead of blocking on each one individually.
  This is the current cutting edge for I/O-heavy tools and is what the fastest
  emerging Linux utilities are starting to adopt instead of just spawning more
  threads. More complex to use correctly, but it's the real answer to "how do you
  go faster than a thread-per-syscall model."

**Important nuance for your own testing**: parallel stat-ing helps enormously on
NVMe/SSD (high queue depth, low seek cost) but can *hurt* on spinning HDDs, where
concurrent requests cause seek thrashing. A serious tool either detects the
underlying device type or exposes a `--workers` flag (which you already have) so
the user can tune it — don't assume more parallelism is always faster.

---

## 5. The Extreme Outlier: WizTree (Windows) — and why it's not directly portable

WizTree (Windows) is famous for scanning an entire drive in seconds by **reading
the NTFS Master File Table (MFT) directly**, bypassing the normal file-by-file
directory-walk API entirely — it's reading raw filesystem metadata off disk in one
sequential pass instead of making millions of individual API calls.

**The Linux-equivalent idea exists but is filesystem-specific and much riskier**:
- **ext4**: `debugfs` (from `e2fsprogs`) can dump the inode table directly from an
  unmounted or read-only-opened block device.
- **XFS**: `xfs_db` offers similar raw metadata inspection.
- **btrfs**: has *built-in* fast usage reporting via `btrfs filesystem du` and
  `btrfs filesystem usage`, because btrfs tracks space usage as first-class
  metadata (extents, qgroups) rather than requiring a full tree walk at all — this
  is the closest "free lunch" available on Linux, worth specifically studying:
  `man btrfs-filesystem`.

**Why I wouldn't chase raw MFT-style reads for Dentry**: it requires root, raw
block-device access, is filesystem-specific (a different implementation per
ext4/XFS/btrfs/ZFS), and is fragile against a mounted, actively-changing
filesystem. It's a fascinating rabbit hole to *understand*, but not something I'd
put in a 13-day scope — the `d_type`/`*at()`/dcache-cache wins above get you 90% of
realistic speed for a fraction of the risk and complexity.

---

## 6. Application-Level Patterns (this is where your own design choices matter most)

- **Bottom-up cached directory sizes**: don't recompute a directory's total size by
  re-walking its subtree every time it's displayed. Compute leaf sizes once, then
  sum upward and **cache the aggregate at each directory level** — this is exactly
  the shape of the `parent_path` lazy-loading idea you already added to Dentry;
  extend it so each directory node stores its own precomputed total, updated
  incrementally on rescan rather than recomputed from scratch.
- **Hard-link deduplication**: track `(device_id, inode_number)` pairs you've
  already counted. If two paths point to the same inode (a hard link), counting
  both would double-report space that's actually only stored once. `du` does this
  internally — worth confirming your scanner does too, since you're already
  capturing inode numbers per your schema.
- **Mount-point boundaries**: compare `st_dev` (device ID) across entries; if a
  subdirectory is actually a different mounted filesystem, real tools either skip
  it by default or clearly flag the boundary (`du -x` behavior) — silently
  including a second mounted drive's contents in a "storage optimizer for this
  disk" report would be a correctness bug worth explicitly guarding against.
- **Incremental rescans via mtime** — you've already built this; it's the same
  principle as everything above: never redo work you have cached evidence is still
  valid.

---

## 7. Actionable Reading List

**Man pages (primary source, read these first)**:
- `man 2 getdents64`, `man 3 readdir`
- `man 2 stat`, `man 2 fstatat`, `man 2 openat`
- `man 2 ioctl_fiemap`
- `man 5 proc` (for `/proc/sys/vm/drop_caches`, useful for honest benchmarking)
- `man btrfs-filesystem` (if you want to see the "metadata already knows usage"
  approach in a real, shipped filesystem)

**Real source code worth reading directly** (small enough to actually read in a
sitting, not GB-scale kernel code):
- `gdu` (Go, parallel walker, same language as your core) —
  https://github.com/dundee/gdu
- `dust` (Rust, uses `jwalk`) — https://github.com/bootandy/dust
- GNU coreutils `du.c` — the naive baseline, useful specifically *because* it's
  simple; good to see exactly what you're improving on.
- `ncdu` source — small, C, extremely lean; a masterclass in low-overhead design
  even without heavy syscall tricks.

**One targeted experiment to actually do**: benchmark `du -sh` vs `ncdu` vs your
own scanner on the *same* large directory, once with a warm cache and once
immediately after `drop_caches` — you'll see the real gap between "syscall
overhead" (what your tool controls) and "raw disk I/O" (what nothing but the
filesystem/hardware controls), which tells you exactly where further optimization
in Dentry would actually pay off versus where you've already hit a hardware floor.
