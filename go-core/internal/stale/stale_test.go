package stale

import (
	"testing"
	"time"

	"dentry/go-core/internal/models"
)

func TestCalculateScoreRespectsCategoryWeights(t *testing.T) {
	now := time.Now()
	old := now.Add(-120 * 24 * time.Hour)

	protected := CalculateScore(models.FileMetadata{
		Path: "/usr/bin/ls", Category: models.CategorySystemProtected, Mtime: old, Atime: old,
	}, now)
	dump := CalculateScore(models.FileMetadata{
		Path: "/var/crash/app.crash", Category: models.CategoryCrashDump, Mtime: old, Atime: old,
	}, now)
	fresh := CalculateScore(models.FileMetadata{
		Path: "/home/alice/doc.txt", Category: models.CategoryUser, Mtime: now, Atime: now,
	}, now)

	if protected >= 0.05 {
		t.Fatalf("expected protected file score < 0.05, got %f", protected)
	}
	if dump <= 0.6 {
		t.Fatalf("expected 120d crash dump score > 0.6, got %f", dump)
	}
	if fresh != 0 {
		t.Fatalf("expected fresh file score = 0, got %f", fresh)
	}
}
