package ml

import (
	"fmt"
	"sort"

	"dentry/go-core/internal/models"
)

// Recommendation thresholds (ported from python-layer/recommend/rules.py).
const (
	CapacityWarningPercent = 80.0
	CapacityCriticalPercent = 90.0

	HighDailyGrowthBytes = 2 * 1024 * 1024 * 1024 // 2 GiB/day

	DuplicateWarningBytes = 1 * 1024 * 1024 * 1024 // 1 GiB
	DuplicateHighBytes    = 5 * 1024 * 1024 * 1024 // 5 GiB

	StaleWarningBytes = 1 * 1024 * 1024 * 1024 // 1 GiB
	StaleHighBytes    = 5 * 1024 * 1024 * 1024 // 5 GiB

	DaysToCapacityWarning  = 30.0
	DaysToCapacityCritical = 14.0
)

// Recommendation is a prioritized plain-language cleanup or capacity insight.
type Recommendation struct {
	Type                  string            `json:"type"`
	Severity              string            `json:"severity"` // critical, high, warning, medium, info
	Title                 string            `json:"title"`
	Message               string            `json:"message"`
	PotentialSavingsBytes int64             `json:"potential_savings_bytes"`
	DaysUntilAction       *float64          `json:"days_until_action,omitempty"`
	Metadata              map[string]any    `json:"metadata,omitempty"`
}

// AnalysisReport combines real disk usage, growth forecast, capacity prediction, and recommendations.
type AnalysisReport struct {
	Root            string              `json:"root,omitempty"`
	Disk            *models.DiskUsage   `json:"disk,omitempty"`
	Stats           *models.StorageStats `json:"stats,omitempty"`
	Forecast        ForecastResult      `json:"forecast"`
	Capacity        *CapacityPrediction `json:"capacity,omitempty"`
	Recommendations []Recommendation    `json:"recommendations"`
}

// GenerateRecommendations evaluates rule-based heuristics and returns sorted recommendations.
func GenerateRecommendations(
	duplicateBytes int64,
	staleBytes int64,
	staleDays int,
	dailyGrowthBytes float64,
	utilizationPercent float64,
	daysUntil90 *float64,
	daysUntil100 *float64,
	categories []models.CategoryBreakdown,
) []Recommendation {
	var recs []Recommendation

	if duplicateBytes >= DuplicateWarningBytes {
		sev := "medium"
		title := "Duplicate files are using extra storage"
		if duplicateBytes >= DuplicateHighBytes {
			sev = "high"
			title = "Duplicate files are consuming significant storage"
		}
		recs = append(recs, Recommendation{
			Type:                  "duplicate_cleanup",
			Severity:              sev,
			Title:                 title,
			Message:               fmt.Sprintf("You have %s in duplicate copies. Review duplicate clusters to reclaim space.", FormatBytes(float64(duplicateBytes))),
			PotentialSavingsBytes: duplicateBytes,
			Metadata:              map[string]any{"duplicate_bytes": duplicateBytes},
		})
	}

	if staleBytes >= StaleWarningBytes {
		sev := "medium"
		if staleBytes >= StaleHighBytes {
			sev = "high"
		}
		recs = append(recs, Recommendation{
			Type:                  "stale_cleanup",
			Severity:              sev,
			Title:                 "Inactive files may be using valuable storage",
			Message:               fmt.Sprintf("%s of files have been inactive for %d+ days. Review old logs, caches, and downloads.", FormatBytes(float64(staleBytes)), staleDays),
			PotentialSavingsBytes: staleBytes,
			Metadata:              map[string]any{"stale_bytes": staleBytes, "stale_days": staleDays},
		})
	}

	if dailyGrowthBytes >= HighDailyGrowthBytes {
		recs = append(recs, Recommendation{
			Type:     "high_growth",
			Severity: "warning",
			Title:    "Storage growth is unusually high",
			Message:  fmt.Sprintf("Storage is growing at roughly %s per day. Check recent logs, caches, and large downloads.", FormatBytes(dailyGrowthBytes)),
			Metadata: map[string]any{"daily_growth_bytes": dailyGrowthBytes},
		})
	}

	zero := 0.0
	switch {
	case utilizationPercent >= CapacityCriticalPercent:
		recs = append(recs, Recommendation{
			Type:            "capacity_critical",
			Severity:        "critical",
			Title:           "Storage is critically full",
			Message:         fmt.Sprintf("Disk is currently at %.1f%% capacity. Free space immediately.", utilizationPercent),
			DaysUntilAction: &zero,
			Metadata:        map[string]any{"utilization_percent": utilizationPercent},
		})
	case daysUntil100 != nil && *daysUntil100 <= DaysToCapacityCritical:
		recs = append(recs, Recommendation{
			Type:            "capacity_critical",
			Severity:        "critical",
			Title:           "Storage may become full soon",
			Message:         fmt.Sprintf("Projected to reach 100%% capacity in %.0f days. Clean unnecessary files soon.", *daysUntil100),
			DaysUntilAction: daysUntil100,
			Metadata:        map[string]any{"utilization_percent": utilizationPercent, "days_until_100": *daysUntil100},
		})
	case daysUntil90 != nil && *daysUntil90 <= DaysToCapacityWarning:
		recs = append(recs, Recommendation{
			Type:            "capacity_warning",
			Severity:        "warning",
			Title:           "Storage capacity warning",
			Message:         fmt.Sprintf("Projected to reach 90%% capacity in %.0f days. Consider reclaiming space.", *daysUntil90),
			DaysUntilAction: daysUntil90,
			Metadata:        map[string]any{"utilization_percent": utilizationPercent, "days_until_90": *daysUntil90},
		})
	case utilizationPercent >= CapacityWarningPercent:
		recs = append(recs, Recommendation{
			Type:     "capacity_warning",
			Severity: "warning",
			Title:    "Storage usage is high",
			Message:  fmt.Sprintf("Disk is currently at %.1f%% capacity. Consider freeing up space.", utilizationPercent),
			Metadata: map[string]any{"utilization_percent": utilizationPercent},
		})
	}

	catRules := map[models.FileCategory][3]string{
		models.CategoryTemp:        {"temp_cleanup", "Temporary files are using storage", "Review temporary files for safe cleanup."},
		models.CategorySystemCache: {"cache_cleanup", "System cache is consuming storage", "Review unused package or app caches."},
		models.CategorySystemLog:   {"log_cleanup", "System logs are consuming storage", "Review older logs to archive or prune."},
		models.CategoryCrashDump:   {"crash_dump_cleanup", "Crash dumps are consuming storage", "Old crash dumps are often safe to remove."},
	}
	for _, c := range categories {
		if c.TotalBytes <= 0 {
			continue
		}
		rule, ok := catRules[c.Category]
		if !ok {
			continue
		}
		recs = append(recs, Recommendation{
			Type:                  rule[0],
			Severity:              "info",
			Title:                 rule[1],
			Message:               fmt.Sprintf("%s belongs to %s. %s", FormatBytes(float64(c.TotalBytes)), c.Category, rule[2]),
			PotentialSavingsBytes: c.TotalBytes,
			Metadata:              map[string]any{"category": c.Category, "bytes": c.TotalBytes},
		})
	}

	order := map[string]int{"critical": 0, "high": 1, "warning": 2, "medium": 3, "info": 4}
	sort.SliceStable(recs, func(i, j int) bool {
		return order[recs[i].Severity] < order[recs[j].Severity]
	})
	return recs
}

// Analyze builds a complete ML analysis report using real statfs capacity and per-root forecasting.
func Analyze(stats *models.StorageStats, snapshots []models.ScanSnapshot, root string, forecastDays int, staleDays int) AnalysisReport {
	if staleDays <= 0 {
		staleDays = 30
	}
	if forecastDays <= 0 {
		forecastDays = DefaultForecastDays
	}

	// If no root explicitly chosen, pick the most recently scanned root so snapshots are never mixed.
	if root == "" && len(snapshots) > 0 {
		root = snapshots[len(snapshots)-1].RootPath
	}

	diskPath := root
	if diskPath == "" {
		diskPath = "/"
	}
	var diskPtr *models.DiskUsage
	if du, err := GetDiskUsage(diskPath); err == nil {
		diskPtr = &du
	}

	forecast := RunForecast(snapshots, root, forecastDays, 3)

	var capPtr *CapacityPrediction
	var util float64
	var d90, d100 *float64
	valid := FilterValidSnapshots(snapshots, root)
	if diskPtr != nil && diskPtr.TotalBytes > 0 {
		util = diskPtr.UsedPercent
		if forecast.Status == "ready" && len(valid) > 0 {
			// Project using partition used bytes shifted by predicted delta from latest root snapshot.
			latest := valid[len(valid)-1]
			shifted := make([]ForecastPoint, len(forecast.ForecastPoints))
			for i, p := range forecast.ForecastPoints {
				delta := p.PredictedBytes - float64(latest.TotalBytes)
				shifted[i] = ForecastPoint{
					Date:           p.Date,
					PredictedBytes: float64(diskPtr.UsedBytes) + delta,
				}
			}
			if cp, err := PredictCapacity(int64(diskPtr.UsedBytes), latest.ScannedAt, diskPtr.TotalBytes, shifted); err == nil {
				capPtr = &cp
				util = cp.CurrentUtilizationPercent
				d90 = cp.DaysUntil90Percent
				d100 = cp.DaysUntil100Percent
			}
		}
	}

	var dupBytes, staleBytes int64
	var cats []models.CategoryBreakdown
	if stats != nil {
		dupBytes = stats.TotalWastedBytes
		staleBytes = stats.TotalStaleBytes
		cats = stats.Categories
	}

	recs := GenerateRecommendations(dupBytes, staleBytes, staleDays, forecast.DailyGrowthBytes, util, d90, d100, cats)

	return AnalysisReport{
		Root:            root,
		Disk:            diskPtr,
		Stats:           stats,
		Forecast:        forecast,
		Capacity:        capPtr,
		Recommendations: recs,
	}
}

// FormatBytes formats a byte count into human-readable binary units.
func FormatBytes(b float64) string {
	if b < 0 {
		return "-" + FormatBytes(-b)
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	for _, u := range units {
		if b < 1024 {
			return fmt.Sprintf("%.2f %s", b, u)
		}
		b /= 1024
	}
	return fmt.Sprintf("%.2f EiB", b)
}
