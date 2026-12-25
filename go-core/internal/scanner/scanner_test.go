package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"dentry/go-core/internal/models"
)

func TestClassifyPath(t *testing.T) {
	tests := []struct {
		path      string
		ext       string
		wantSys   bool
		wantCat   models.FileCategory
	}{
		{"/home/alice/project/src/lib/utils.go", ".go", false, models.CategoryUser},
		{"/home/alice/project/bin/server", "", false, models.CategoryUser},
		{"/home/alice/venv/bin/pip", "", false, models.CategoryUser},
		{"/home/alice/app/etc/config.yaml", ".yaml", false, models.CategoryUser},
		{"/usr/bin/ls", "", true, models.CategorySystemProtected},
		{"/usr/lib/libc.so", ".so", true, models.CategorySystemProtected},
		{"/etc/fstab", "", true, models.CategorySystemProtected},
		{"/var/log/syslog", "", true, models.CategorySystemLog},
		{"/home/alice/app/debug.log", ".log", false, models.CategorySystemLog},
		{"/var/cache/apt/pkgcache.bin", ".bin", true, models.CategorySystemCache},
		{"/var/crash/app.crash", ".crash", true, models.CategoryCrashDump},
		{"/home/alice/core.dmp", ".dmp", false, models.CategoryCrashDump},
		{"/tmp/build.tmp", ".tmp", true, models.CategoryTemp},
		{"/home/alice/notes.tmp", ".tmp", false, models.CategoryTemp},
	}

	for _, tc := range tests {
		gotSys, gotCat := ClassifyPath(tc.path, tc.ext)
		if gotSys != tc.wantSys || gotCat != tc.wantCat {
			t.Errorf("ClassifyPath(%q, %q) = (%v, %q), want (%v, %q)",
				tc.path, tc.ext, gotSys, gotCat, tc.wantSys, tc.wantCat)
		}
	}
}

func TestScannerWideTreeNoDeadlock(t *testing.T) {
	root := t.TempDir()
	// Create a fan-out of subdirectories with files to exercise the work queue.
	const numDirs = 120
	for i := 0; i < numDirs; i++ {
		d := filepath.Join(root, fmt.Sprintf("dir_%03d", i))
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "sub", "file.txt"), []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	out := make(chan models.FileMetadata, 64)
	done := make(chan int, 1)
	go func() {
		count := 0
		for range out {
			count++
		}
		done <- count
	}()

	s := New(ScanConfig{RootPath: root, NumWorkers: 4})
	stats, err := s.Scan(context.Background(), out)
	close(out)
	collected := <-done

	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if stats.FilesScanned != numDirs || collected != numDirs {
		t.Fatalf("expected %d files scanned/collected, got %d/%d", numDirs, stats.FilesScanned, collected)
	}
}
