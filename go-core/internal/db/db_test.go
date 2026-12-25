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
	if err := d.AssignDuplicateGroups(ctx); err != nil {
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

func TestUserVersionSkipsRepeatedBackfill(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "versioned.db")

	d, err := Open(dbPath, "")
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}
	var ver int
	if err := d.Conn.QueryRow("PRAGMA user_version;").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("expected user_version=%d, got %d", currentSchemaVersion, ver)
	}

	// Insert a unique hashed file (content_hash set, duplicate_group_id NULL).
	now := time.Now()
	if err := d.UpsertFileBatch(context.Background(), []models.FileMetadata{
		{Path: "/home/a/unique.bin", Size: 123, Mtime: now, Atime: now, Inode: 9, ContentHash: "uniquehash", Category: models.CategoryUser, LastScannedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	// Reopening must keep user_version and leave unique file's duplicate_group_id NULL without errors.
	d2, err := Open(dbPath, "")
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer d2.Close()

	var dupGroup *string
	if err := d2.Conn.QueryRow("SELECT duplicate_group_id FROM files WHERE path = '/home/a/unique.bin'").Scan(&dupGroup); err != nil {
		t.Fatal(err)
	}
	if dupGroup != nil {
		t.Fatalf("expected unique file duplicate_group_id to remain NULL, got %q", *dupGroup)
	}
}

func TestV2SchemaIndexesDirsAndDeleteSync(t *testing.T) {
	d := openTempDB(t)
	ctx := context.Background()

	// Dead indexes must not exist.
	for _, dead := range []string{"idx_files_dup_ext", "idx_files_stale_score_ext", "idx_files_parent"} {
		var name string
		err := d.Conn.QueryRow("SELECT name FROM sqlite_master WHERE type='index' AND name=?", dead).Scan(&name)
		if err == nil {
			t.Fatalf("expected dead index %q to be absent", dead)
		}
	}

	now := time.Now()
	if err := d.UpsertFileBatch(ctx, []models.FileMetadata{
		{Path: "/home/a/d1/f1.bin", Size: 500, Mtime: now, Atime: now, Inode: 1, ContentHash: "h1", Category: models.CategoryUser, LastScannedAt: now},
		{Path: "/home/a/d1/f2.bin", Size: 500, Mtime: now, Atime: now, Inode: 2, ContentHash: "h1", Category: models.CategoryUser, LastScannedAt: now},
		{Path: "/home/a/d2/f3.bin", Size: 500, Mtime: now, Atime: now, Inode: 3, ContentHash: "h1", Category: models.CategoryUser, LastScannedAt: now},
	}); err != nil {
		t.Fatal(err)
	}

	// Normalized dirs should only contain 2 rows (/home/a/d1 and /home/a/d2).
	var dirCount int
	if err := d.Conn.QueryRow("SELECT COUNT(*) FROM dirs").Scan(&dirCount); err != nil {
		t.Fatal(err)
	}
	if dirCount != 2 {
		t.Fatalf("expected 2 normalized dirs rows, got %d", dirCount)
	}

	if err := d.AssignDuplicateGroups(ctx); err != nil {
		t.Fatal(err)
	}

	stats, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalWastedBytes != 1000 || stats.TotalDuplicateFiles != 3 {
		t.Fatalf("expected wasted=1000 copies=3, got wasted=%d copies=%d", stats.TotalWastedBytes, stats.TotalDuplicateFiles)
	}

	// Delete one duplicate copy -> wasted drops from 1000 to 500 automatically.
	var id1 int64
	if err := d.Conn.QueryRow("SELECT id FROM files WHERE path = '/home/a/d1/f1.bin'").Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteFileByID(ctx, id1); err != nil {
		t.Fatal(err)
	}
	stats2, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.TotalWastedBytes != 500 || stats2.TotalDuplicateFiles != 2 {
		t.Fatalf("expected wasted=500 copies=2 after delete, got wasted=%d copies=%d", stats2.TotalWastedBytes, stats2.TotalDuplicateFiles)
	}

	// BrowseDirectory should find subdirectories via dirs range scan.
	resp, err := d.BrowseDirectory(ctx, "/home/a")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("expected 2 subdirectories under /home/a, got %d", len(resp.Items))
	}
}

func TestSummaryCacheHitsInvalidationAndIsolation(t *testing.T) {
	d := openTempDB(t)
	ctx := context.Background()
	now := time.Now()

	if err := d.UpsertFileBatch(ctx, []models.FileMetadata{
		{Path: "/home/c/a.bin", Size: 100, Mtime: now, Atime: now, Inode: 1, ContentHash: "ch", Category: models.CategoryUser, LastScannedAt: now},
		{Path: "/home/c/b.bin", Size: 100, Mtime: now, Atime: now, Inode: 2, ContentHash: "ch", Category: models.CategoryUser, LastScannedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.AssignDuplicateGroups(ctx); err != nil {
		t.Fatal(err)
	}

	g0 := d.CacheGeneration()
	s1, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s1.TotalFiles != 2 || s1.TotalWastedBytes != 100 {
		t.Fatalf("unexpected initial stats: %+v", s1)
	}

	// Mutating caller copy must not corrupt cached entry.
	s1.TotalFiles = 99999
	s2, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s2.TotalFiles != 2 {
		t.Fatalf("cache was mutated by caller! got TotalFiles=%d", s2.TotalFiles)
	}

	// Deleting a row bumps generation and yields fresh stats immediately.
	var id int64
	_ = d.Conn.QueryRow("SELECT id FROM files WHERE path = '/home/c/a.bin'").Scan(&id)
	if err := d.DeleteFileByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	if d.CacheGeneration() <= g0 {
		t.Fatalf("expected CacheGeneration to advance after DeleteFileByID")
	}
	s3, err := d.GetStorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s3.TotalFiles != 1 || s3.TotalWastedBytes != 0 {
		t.Fatalf("expected stale cache to be invalidated (files=1 wasted=0), got %+v", s3)
	}

	// Background warmer must rebuild cache after mutation and exit cleanly on cancel.
	wctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.StartCacheWarmer(wctx)
		close(done)
	}()
	if err := d.UpsertFileBatch(ctx, []models.FileMetadata{
		{Path: "/home/c/c.bin", Size: 200, Mtime: now, Atime: now, Inode: 3, Category: models.CategoryUser, LastScannedAt: now},
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if cached, ok := d.getCachedStats(); !ok || cached.TotalFiles != 2 {
		t.Fatalf("expected background warmer to populate fresh stats (TotalFiles=2), got ok=%v %+v", ok, cached)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cache warmer did not exit on context cancel")
	}
}
