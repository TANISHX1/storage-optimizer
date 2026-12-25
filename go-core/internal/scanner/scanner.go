package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"dentry/go-core/internal/models"
)

// ============================================================================
// CONCURRENT FILESYSTEM SCANNER & LINUX METADATA EXTRACTOR
//
// INCREMENTAL RE-SCANNING & METADATA CAPTURE (PHASE 4):
// 1. Safe Symlink Handling (os.Lstat):
//    - Avoids circular symlink loops by inspecting inodes without following links.
//
// 2. Linux Inode & Timestamp Resolution (syscall.Stat_t):
//    - Captures nanosecond mtime, atime, and inode numbers directly from the VFS.
//
// 3. Scan Timestamp Tagging:
//    - Every discovered file is tagged with ScanStartTime.
//    - Unchanged files retain this timestamp during SQLite upsert.
//    - Stale/deleted files have last_scanned_at < ScanStartTime, allowing precise pruning.
// ============================================================================

// ScanConfig holds operational parameters for the scanner.
type ScanConfig struct {
	RootPath      string        // Root directory to traverse
	NumWorkers    int           // Concurrency level (defaults to runtime.NumCPU())
	ChannelBuffer int           // Buffer capacity for file output channel
	ProgressFunc  func(p Stats) // Optional progress callback for CLI/GUI
}

// Stats tracks real-time progress and aggregated metrics during a scan.
type Stats struct {
	FilesScanned int64         // Count of regular files processed
	DirsScanned  int64         // Count of directories traversed
	TotalBytes   int64         // Aggregated size of all scanned regular files
	ErrorsCount  int64         // Non-fatal permission or access errors encountered
	PrunedCount  int64         // Stale file rows pruned from DB because they were deleted on disk
	ScanStart    time.Time     // Timestamp when scan initiated
	Duration     time.Duration // Time elapsed since scan started
}

// Scanner orchestrates the concurrent directory traversal.
type Scanner struct {
	config ScanConfig
	stats  Stats
}

// New creates a new Scanner instance with validated configurations.
func New(cfg ScanConfig) *Scanner {
	if cfg.NumWorkers <= 0 {
		cfg.NumWorkers = runtime.NumCPU()
	}
	if cfg.ChannelBuffer <= 0 {
		cfg.ChannelBuffer = 2048
	}
	return &Scanner{config: cfg}
}

// Scan traverses the configured root path, streaming discovered FileMetadata into outChan.
// Uses a mutex/cond-backed work queue instead of a fixed-size self-feeding channel
// so workers can never self-deadlock on wide/deep directory trees.
func (s *Scanner) Scan(ctx context.Context, outChan chan<- models.FileMetadata) (Stats, error) {
	startTime := time.Now()

	absRoot, err := filepath.Abs(s.config.RootPath)
	if err != nil {
		return s.stats, fmt.Errorf("invalid root path %q: %w", s.config.RootPath, err)
	}

	rootInfo, err := os.Lstat(absRoot)
	if err != nil {
		return s.stats, fmt.Errorf("cannot access root path %q: %w", absRoot, err)
	}
	if !rootInfo.IsDir() {
		return s.stats, fmt.Errorf("specified root path %q is not a directory", absRoot)
	}

	q := &dirQueue{items: []string{absRoot}}
	q.cond = sync.NewCond(&q.mu)

	// Wake all workers if context is canceled.
	stopWake := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		q.closed = true
		q.cond.Broadcast()
		q.mu.Unlock()
	})
	defer stopWake()

	var (
		filesScanned int64
		dirsScanned  int64
		totalBytes   int64
		errorsCount  int64
		active       int64
		workerWg     sync.WaitGroup
	)

	for w := 0; w < s.config.NumWorkers; w++ {
		workerWg.Add(1)
		go func() {
			defer workerWg.Done()

			for {
				dirPath, ok := q.pop(ctx, &active)
				if !ok {
					return
				}

				subdirs := s.processDirectory(
					ctx,
					dirPath,
					startTime,
					outChan,
					&filesScanned,
					&dirsScanned,
					&totalBytes,
					&errorsCount,
				)

				q.doneAndPush(subdirs, &active)
			}
		}()
	}

	workerWg.Wait()

	s.stats = Stats{
		FilesScanned: atomic.LoadInt64(&filesScanned),
		DirsScanned:  atomic.LoadInt64(&dirsScanned),
		TotalBytes:   atomic.LoadInt64(&totalBytes),
		ErrorsCount:  atomic.LoadInt64(&errorsCount),
		ScanStart:    startTime,
		Duration:     time.Since(startTime),
	}

	return s.stats, ctx.Err()
}

type dirQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []string
	closed bool
}

func (q *dirQueue) pop(ctx context.Context, active *int64) (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for len(q.items) == 0 {
		if q.closed || ctx.Err() != nil {
			return "", false
		}
		if atomic.LoadInt64(active) == 0 {
			q.closed = true
			q.cond.Broadcast()
			return "", false
		}
		q.cond.Wait()
	}

	last := len(q.items) - 1
	dir := q.items[last]
	q.items = q.items[:last]
	atomic.AddInt64(active, 1)
	return dir, true
}

func (q *dirQueue) doneAndPush(subdirs []string, active *int64) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(subdirs) > 0 && !q.closed {
		q.items = append(q.items, subdirs...)
	}
	remaining := atomic.AddInt64(active, -1)
	if len(q.items) == 0 && remaining == 0 {
		q.closed = true
		q.cond.Broadcast()
		return
	}
	if len(subdirs) > 0 {
		q.cond.Broadcast()
	}
}

// processDirectory reads directory entries, returns discovered subdirs,
// and streams regular file metadata to outChan.
func (s *Scanner) processDirectory(
	ctx context.Context,
	dirPath string,
	scanStartTime time.Time,
	outChan chan<- models.FileMetadata,
	filesScanned *int64,
	dirsScanned *int64,
	totalBytes *int64,
	errorsCount *int64,
) []string {
	atomic.AddInt64(dirsScanned, 1)

	f, err := os.Open(dirPath)
	if err != nil {
		atomic.AddInt64(errorsCount, 1)
		return nil
	}
	defer f.Close()

	names, err := f.Readdirnames(-1)
	if err != nil {
		atomic.AddInt64(errorsCount, 1)
		return nil
	}

	var subdirs []string
	for _, name := range names {
		if ctx.Err() != nil {
			return nil
		}

		fullPath := filepath.Join(dirPath, name)

		info, err := os.Lstat(fullPath)
		if err != nil {
			atomic.AddInt64(errorsCount, 1)
			continue
		}

		mode := info.Mode()

		if mode.IsDir() {
			subdirs = append(subdirs, fullPath)
			continue
		}

		if !mode.IsRegular() {
			continue
		}

		meta := extractLinuxMetadata(fullPath, info, scanStartTime)

		atomic.AddInt64(filesScanned, 1)
		atomic.AddInt64(totalBytes, meta.Size)

		select {
		case outChan <- meta:
		case <-ctx.Done():
			return nil
		}
	}

	if s.config.ProgressFunc != nil {
		s.config.ProgressFunc(Stats{
			FilesScanned: atomic.LoadInt64(filesScanned),
			DirsScanned:  atomic.LoadInt64(dirsScanned),
			TotalBytes:   atomic.LoadInt64(totalBytes),
			ErrorsCount:  atomic.LoadInt64(errorsCount),
			ScanStart:    scanStartTime,
		})
	}

	return subdirs
}

// extractLinuxMetadata pulls Inode, Dev, Atime, Mtime, and classifies system path categories.
func extractLinuxMetadata(path string, info os.FileInfo, scanTime time.Time) models.FileMetadata {
	size := info.Size()
	mtime := info.ModTime()
	atime := mtime
	var inode, dev uint64

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		inode = uint64(stat.Ino)
		dev = uint64(stat.Dev)
		atime = time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
		mtime = time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec)
	}

	ext := strings.ToLower(filepath.Ext(path))
	isSystem, category := ClassifyPath(path, ext)

	return models.FileMetadata{
		Path:          path,
		Size:          size,
		Mtime:         mtime,
		Atime:         atime,
		Inode:         inode,
		Dev:           dev,
		Extension:     ext,
		ParentPath:    filepath.Dir(filepath.Clean(path)),
		IsSystem:      isSystem,
		Category:      category,
		LastScannedAt: scanTime,
	}
}

var protectedOSPrefixes = []string{
	"/usr/bin/", "/usr/sbin/", "/usr/lib/", "/usr/lib64/", "/usr/libexec/",
	"/usr/share/", "/usr/include/", "/usr/",
	"/bin/", "/sbin/", "/lib/", "/lib64/",
	"/etc/", "/boot/", "/sys/", "/proc/", "/dev/", "/opt/",
}

// ClassifyPath categorizes files into system protected, system log, temp, crash dumps, or user files.
// System hierarchy checks are strictly anchored at filesystem root using HasPrefix so user projects
// like /home/alice/app/lib/ or /home/alice/venv/bin/ are never misclassified as protected OS files.
func ClassifyPath(path string, ext string) (isSystem bool, category models.FileCategory) {
	cleanPath := filepath.ToSlash(filepath.Clean(path))

	// 1. Crash Dumps & Application Core Snapshots
	if strings.HasPrefix(cleanPath, "/var/crash/") ||
		strings.HasPrefix(cleanPath, "/var/lib/systemd/coredump/") ||
		strings.Contains(cleanPath, "/CrashDumps/") ||
		ext == ".core" || ext == ".dmp" || ext == ".crash" {
		isSys := strings.HasPrefix(cleanPath, "/var/")
		return isSys, models.CategoryCrashDump
	}

	// 2. System and Application Logs
	if strings.HasPrefix(cleanPath, "/var/log/") ||
		strings.HasSuffix(cleanPath, ".log") ||
		strings.Contains(cleanPath, ".log.") {
		isSys := strings.HasPrefix(cleanPath, "/var/") || strings.HasPrefix(cleanPath, "/usr/")
		return isSys, models.CategorySystemLog
	}

	// 3. System and Package Caches
	if strings.HasPrefix(cleanPath, "/var/cache/") || strings.HasPrefix(cleanPath, "/var/spool/") {
		return true, models.CategorySystemCache
	}

	// 4. Temporary files (/tmp, /var/tmp)
	if strings.HasPrefix(cleanPath, "/tmp/") || strings.HasPrefix(cleanPath, "/var/tmp/") || ext == ".tmp" || ext == ".temp" {
		isSys := strings.HasPrefix(cleanPath, "/tmp/") || strings.HasPrefix(cleanPath, "/var/tmp/")
		return isSys, models.CategoryTemp
	}

	// 5. Critical Protected OS Files (anchored at root!)
	for _, prefix := range protectedOSPrefixes {
		if strings.HasPrefix(cleanPath, prefix) {
			return true, models.CategorySystemProtected
		}
	}
	if strings.HasPrefix(cleanPath, "/var/") {
		return true, models.CategorySystemProtected
	}

	// 6. Default User Files
	return false, models.CategoryUser
}
