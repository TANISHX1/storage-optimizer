package ml

import (
	"math"
	"testing"
	"time"

	"dentry/go-core/internal/models"
)

func makeLinearSnapshots(root string, n int, startBytes int64, stepBytes int64) []models.ScanSnapshot {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	snaps := make([]models.ScanSnapshot, n)
	for i := 0; i < n; i++ {
		snaps[i] = models.ScanSnapshot{
			ID:         int64(i + 1),
			ScannedAt:  base.Add(time.Duration(i) * 24 * time.Hour),
			RootPath:   root,
			TotalFiles: int64(100 + i*10),
			TotalBytes: startBytes + int64(i)*stepBytes,
		}
	}
	return snaps
}

func TestRunForecastLinearAndRootIsolation(t *testing.T) {
	snaps := makeLinearSnapshots("/home/alice", 10, 1_000_000_000, 100_000_000)
	// Mix in noise from another root — must be ignored when root="/home/alice".
	snaps = append(snaps, models.ScanSnapshot{
		ID: 99, ScannedAt: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		RootPath: "/home/other", TotalFiles: 5000, TotalBytes: 999_999_999_999,
	})

	res := RunForecast(snaps, "/home/alice", 30, 3)
	if res.Status != "ready" {
		t.Fatalf("expected status=ready, got %q (%s)", res.Status, res.Message)
	}
	if res.SnapshotsUsed != 10 {
		t.Fatalf("expected 10 snapshots used for /home/alice, got %d", res.SnapshotsUsed)
	}
	if len(res.ForecastPoints) != 30 {
		t.Fatalf("expected 30 forecast points, got %d", len(res.ForecastPoints))
	}
	last := res.ForecastPoints[29].PredictedBytes
	expected := float64(1_000_000_000 + 39*100_000_000)
	if math.Abs(last-expected) > 50_000_000 {
		t.Fatalf("expected day-30 forecast near %.0f, got %.0f (model=%s)", expected, last, res.Model)
	}
}

func TestRunForecastWarmingUp(t *testing.T) {
	snaps := makeLinearSnapshots("/home/alice", 3, 1000, 100)
	res := RunForecast(snaps, "/home/alice", 30, 3)
	if res.Status != "warming_up" {
		t.Fatalf("expected warming_up, got %q", res.Status)
	}
}

func TestGenerateRecommendationsSorting(t *testing.T) {
	d5 := 5.0
	recs := GenerateRecommendations(
		6*1024*1024*1024, // 6 GiB dups (high)
		2*1024*1024*1024, // 2 GiB stale (medium)
		30,
		3*1024*1024*1024, // 3 GiB/day (warning)
		92.0,             // critical
		nil,
		&d5,
		[]models.CategoryBreakdown{{Category: models.CategoryTemp, TotalBytes: 5000}},
	)
	if len(recs) < 5 {
		t.Fatalf("expected at least 5 recommendations, got %d", len(recs))
	}
	if recs[0].Severity != "critical" || recs[1].Severity != "high" {
		t.Fatalf("expected critical then high first, got %q then %q", recs[0].Severity, recs[1].Severity)
	}
}

func TestGetDiskUsage(t *testing.T) {
	du, err := GetDiskUsage("/")
	if err != nil {
		t.Fatalf("GetDiskUsage failed: %v", err)
	}
	if du.TotalBytes == 0 {
		t.Fatalf("expected non-zero total bytes for /")
	}
}
