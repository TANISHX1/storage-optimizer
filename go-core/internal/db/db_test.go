package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"dentry/go-core/internal/models"
)

func openTempDB(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestGetSnapshotsReturnsNewestChronologically(t *testing.T) {
	d := openTempDB(t)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := d.RecordSnapshot(ctx, "/home/alice", int64(10+i), int64(1000+i)); err != nil {
			t.Fatal(err)
		}
		// Force distinct unix timestamps
		_, err := d.Conn.Exec(`UPDATE scan_snapshots SET scanned_at = ? WHERE id = (SELECT MAX(id) FROM scan_snapshots)`, int64(1000+i*10))
		if err != nil {
			t.Fatal(err)
		}
	}

	snaps, err := d.GetSnapshots(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(snaps))
	}
	if snaps[0].TotalBytes != 1003 || snaps[1].TotalBytes != 1004 {
		t.Fatalf("expected newest 2 snapshots [1003, 1004], got [%d, %d]", snaps[0].TotalBytes, snaps[1].TotalBytes)
	}
}

func TestGetStorageStatsHardlinkWastedBytesMatchesDedup(t *testing.T) {
	d := openTempDB(t)
	ctx := context.Background()
	now := time.Now()

	files := []models.FileMetadata{
		{Path: "/home/a/orig.bin", Size: 1000, Mtime: now, Atime: now, Inode: 101, ContentHash: "abc", DuplicateGroupID: "abc", Category: models.CategoryUser, LastScannedAt: now},
		{Path: "/home/a/hardlink.bin", Size: 1000, Mtime: now, Atime: now, Inode: 101, ContentHash: "abc", DuplicateGroupID: "abc", Category: models.CategoryUser, LastScannedAt: now},
		{Path: "/home/a/copy.bin", Size: 1000, Mtime: now, Atime: now, Inode: 102, ContentHash: "abc", DuplicateGroupID: "abc", Category: models.CategoryUser, LastScannedAt: now},
	}
	if err := d.UpsertFileBatch(ctx, files); err != nil {
		t.Fatal(err)
	}

	stats, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, dupWasted, err := d.GetDuplicateGroupsPaginated(ctx, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalWastedBytes != 1000 || dupWasted != 1000 {
		t.Fatalf("expected hardlink-aware wasted bytes = 1000 in both, got stats=%d dedup=%d", stats.TotalWastedBytes, dupWasted)
	}
}

func TestPruneEscapesLikeWildcards(t *testing.T) {
	d := openTempDB(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	now := time.Now()

	files := []models.FileMetadata{
		{Path: "/tmp/a_b/gone.txt", Size: 10, Mtime: old, Atime: old, Inode: 1, Category: models.CategoryTemp, LastScannedAt: old},
		{Path: "/tmp/axb/keep.txt", Size: 10, Mtime: old, Atime: old, Inode: 2, Category: models.CategoryTemp, LastScannedAt: old},
	}
	if err := d.UpsertFileBatch(ctx, files); err != nil {
		t.Fatal(err)
	}

	pruned, err := d.PruneDeletedFiles(ctx, "/tmp/a_b", now)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 1 {
		t.Fatalf("expected only 1 row pruned under /tmp/a_b, got %d", pruned)
	}
}

func TestBatchWriterFlushesOnCanceledContext(t *testing.T) {
	d := openTempDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	in := make(chan models.FileMetadata, 10)
	errCh := make(chan error, 10)

	done := make(chan struct{})
	go func() {
		d.BatchWriter(ctx, in, 500, time.Hour, errCh)
		close(done)
	}()

	now := time.Now()
	in <- models.FileMetadata{Path: "/home/a/flush.txt", Size: 42, Mtime: now, Atime: now, Inode: 5, Category: models.CategoryUser, LastScannedAt: now}
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	total, _, err := d.GetTotalStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("expected buffered record to flush on cancel, got total=%d", total)
	}
}
