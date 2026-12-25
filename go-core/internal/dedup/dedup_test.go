package dedup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dentry/go-core/internal/db"
	"dentry/go-core/internal/models"
)

func TestDedupMultiPass(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "dedup.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// Create 2 identical files and 1 same-size different file
	p1 := filepath.Join(dir, "a.bin")
	p2 := filepath.Join(dir, "b.bin")
	p3 := filepath.Join(dir, "c.bin")
	contentA := []byte("identical-payload-123456")
	contentC := []byte("different-payload-654321")
	_ = os.WriteFile(p1, contentA, 0644)
	_ = os.WriteFile(p2, contentA, 0644)
	_ = os.WriteFile(p3, contentC, 0644)

	now := time.Now()
	ctx := context.Background()
	meta := []models.FileMetadata{
		{Path: p1, Size: int64(len(contentA)), Mtime: now, Atime: now, Inode: 1, Category: models.CategoryUser, LastScannedAt: now},
		{Path: p2, Size: int64(len(contentA)), Mtime: now, Atime: now, Inode: 2, Category: models.CategoryUser, LastScannedAt: now},
		{Path: p3, Size: int64(len(contentC)), Mtime: now, Atime: now, Inode: 3, Category: models.CategoryUser, LastScannedAt: now},
	}
	if err := database.UpsertFileBatch(ctx, meta); err != nil {
		t.Fatal(err)
	}

	engine := New(database, Config{NumWorkers: 2})
	report, err := engine.Execute(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.TotalGroups != 1 {
		t.Fatalf("expected 1 duplicate group, got %d", report.TotalGroups)
	}
	if report.TotalWastedBytes != int64(len(contentA)) {
		t.Fatalf("expected %d wasted bytes, got %d", len(contentA), report.TotalWastedBytes)
	}
}
