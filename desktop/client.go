package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// DefaultSocketPath matches go-core/internal/api.DefaultSocketPath.
func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "dentry.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("dentry-%d.sock", os.Getuid()))
}

// Client speaks HTTP over the Dentry Unix domain socket.
type Client struct {
	socketPath string
	http       *http.Client
}

// NewClient constructs a UDS-backed API client.
func NewClient(socketPath string) *Client {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	return &Client{
		socketPath: socketPath,
		http: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

func (c *Client) getJSON(path string, out any) error {
	resp, err := c.http.Get("http://dentry" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(bytes.TrimSpace(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) postJSON(path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := c.http.Post("http://dentry"+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(bytes.TrimSpace(b)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// --- DTOs mirroring go-core JSON contracts ---

type HealthResp struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	Version   string `json:"version"`
	Transport string `json:"transport"`
}

type CategoryBreakdown struct {
	Category   string `json:"category"`
	TotalFiles int64  `json:"total_files"`
	TotalBytes int64  `json:"total_bytes"`
}

type StorageStats struct {
	TotalFiles          int64               `json:"total_files"`
	TotalBytes          int64               `json:"total_bytes"`
	TotalDuplicates     int                 `json:"total_duplicates"`
	TotalDuplicateFiles int                 `json:"total_duplicate_files"`
	TotalWastedBytes    int64               `json:"total_wasted_bytes"`
	TotalStaleFiles     int                 `json:"total_stale_files"`
	TotalStaleBytes     int64               `json:"total_stale_bytes"`
	TotalSnapshots      int                 `json:"total_snapshots"`
	Categories          []CategoryBreakdown `json:"categories"`
}

type FileItem struct {
	ID             int64     `json:"id"`
	Path           string    `json:"path"`
	Size           int64     `json:"size"`
	Mtime          time.Time `json:"mtime"`
	Atime          time.Time `json:"atime"`
	Inode          uint64    `json:"inode"`
	StalenessScore float64   `json:"staleness_score"`
	Category       string    `json:"category"`
	IsHardlink     bool      `json:"is_hardlink"`
}

type DuplicateGroup struct {
	ContentHash    string     `json:"content_hash"`
	FileSize       int64      `json:"file_size"`
	DuplicateCount int        `json:"duplicate_count"`
	HardlinkCount  int        `json:"hardlink_count"`
	HasHardlinks   bool       `json:"has_hardlinks"`
	WastedBytes    int64      `json:"wasted_bytes"`
	Files          []FileItem `json:"files"`
}

type DedupReport struct {
	TotalGroups         int              `json:"total_groups"`
	TotalDuplicateFiles int              `json:"total_duplicate_files"`
	TotalWastedBytes    int64            `json:"total_wasted_bytes"`
	Page                int              `json:"page"`
	TotalPages          int              `json:"total_pages"`
	Groups              []DuplicateGroup `json:"groups"`
}

type StaleReport struct {
	ThresholdDays int        `json:"threshold_days"`
	TotalFiles    int        `json:"total_files"`
	TotalBytes    int64      `json:"total_bytes"`
	Page          int        `json:"page"`
	TotalPages    int        `json:"total_pages"`
	Files         []FileItem `json:"files"`
}

type ScanSnapshot struct {
	ID         int64     `json:"id"`
	ScannedAt  time.Time `json:"scanned_at"`
	RootPath   string    `json:"root_path"`
	TotalFiles int64     `json:"total_files"`
	TotalBytes int64     `json:"total_bytes"`
}

type ScanStatus struct {
	Status       string `json:"status"`
	TargetPath   string `json:"target_path"`
	FilesScanned int64  `json:"files_scanned"`
	DirsScanned  int64  `json:"dirs_scanned"`
	TotalBytes   int64  `json:"total_bytes"`
	PrunedRows   int64  `json:"pruned_rows"`
	Error        string `json:"error"`
}

type DiskUsage struct {
	Path        string  `json:"path"`
	TotalBytes  uint64  `json:"total_bytes"`
	FreeBytes   uint64  `json:"free_bytes"`
	AvailBytes  uint64  `json:"avail_bytes"`
	UsedBytes   uint64  `json:"used_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

type ForecastPoint struct {
	Date           time.Time `json:"date"`
	PredictedBytes float64   `json:"predicted_bytes"`
}

type ForecastResult struct {
	Status            string          `json:"status"`
	Root              string          `json:"root"`
	Model             string          `json:"model"`
	SnapshotsUsed     int             `json:"snapshots_used"`
	SnapshotsRequired int             `json:"snapshots_required"`
	HistoryDays       float64         `json:"history_days"`
	Message           string          `json:"message"`
	MAEBytes          float64         `json:"mae_bytes"`
	RMSEBytes         float64         `json:"rmse_bytes"`
	MAPEPercent       float64         `json:"mape_percent"`
	DailyGrowthBytes  float64         `json:"daily_growth_bytes"`
	ForecastPoints    []ForecastPoint `json:"forecast_points"`
}

type CapacityPrediction struct {
	TotalCapacityBytes        uint64   `json:"total_capacity_bytes"`
	CurrentUtilizationPercent float64  `json:"current_utilization_percent"`
	DaysUntil90Percent        *float64 `json:"days_until_90_percent"`
	DaysUntil100Percent       *float64 `json:"days_until_100_percent"`
}

type Recommendation struct {
	Type                  string `json:"type"`
	Severity              string `json:"severity"`
	Title                 string `json:"title"`
	Message               string `json:"message"`
	PotentialSavingsBytes int64  `json:"potential_savings_bytes"`
}

type AnalysisReport struct {
	Root            string              `json:"root"`
	Disk            *DiskUsage          `json:"disk"`
	Stats           *StorageStats       `json:"stats"`
	Forecast        ForecastResult      `json:"forecast"`
	Capacity        *CapacityPrediction `json:"capacity"`
	Recommendations []Recommendation    `json:"recommendations"`
}

type ActionLog struct {
	ID            int64     `json:"id"`
	FilePath      string    `json:"file_path"`
	ActionMode    string    `json:"action_mode"`
	TrashedToPath *string   `json:"trashed_to_path"`
	FileSize      int64     `json:"file_size"`
	Status        string    `json:"status"`
	PerformedAt   time.Time `json:"performed_at"`
}

type ActionResponse struct {
	Success        bool   `json:"success"`
	Mode           string `json:"mode"`
	ProcessedCount int    `json:"processed_count"`
	FreedBytes     int64  `json:"freed_bytes"`
	Error          string `json:"error"`
}

func (c *Client) Health() (HealthResp, error) {
	var r HealthResp
	return r, c.getJSON("/api/v1/health", &r)
}

func (c *Client) Stats() (StorageStats, error) {
	var r StorageStats
	return r, c.getJSON("/api/v1/stats", &r)
}

func (c *Client) Roots() ([]string, error) {
	var r struct {
		Roots []string `json:"roots"`
	}
	err := c.getJSON("/api/v1/roots", &r)
	return r.Roots, err
}

func (c *Client) Duplicates(page, limit int) (DedupReport, error) {
	var r DedupReport
	err := c.getJSON(fmt.Sprintf("/api/v1/files/duplicates?page=%d&limit=%d", page, limit), &r)
	return r, err
}

func (c *Client) Stale(days, page, limit int) (StaleReport, error) {
	var r StaleReport
	err := c.getJSON(fmt.Sprintf("/api/v1/files/stale?days=%d&min_score=0.05&page=%d&limit=%d", days, page, limit), &r)
	return r, err
}

func (c *Client) Snapshots(root string, limit int) ([]ScanSnapshot, error) {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	if root != "" {
		q.Set("root", root)
	}
	var r struct {
		Snapshots []ScanSnapshot `json:"snapshots"`
	}
	err := c.getJSON("/api/v1/snapshots?"+q.Encode(), &r)
	return r.Snapshots, err
}

func (c *Client) Analysis(root string, days int) (AnalysisReport, error) {
	q := url.Values{}
	q.Set("days", strconv.Itoa(days))
	if root != "" {
		q.Set("root", root)
	}
	var r AnalysisReport
	err := c.getJSON("/api/v1/analysis?"+q.Encode(), &r)
	return r, err
}

func (c *Client) StartScan(path string, workers int) error {
	return c.postJSON("/api/v1/scan", map[string]any{
		"path":    path,
		"workers": workers,
	}, nil)
}

func (c *Client) ScanStatus() (ScanStatus, error) {
	var r ScanStatus
	return r, c.getJSON("/api/v1/scan/status", &r)
}

func (c *Client) ExecuteAction(ids []int64, mode string) (ActionResponse, error) {
	var r ActionResponse
	err := c.postJSON("/api/v1/actions", map[string]any{
		"ids":  ids,
		"mode": mode,
	}, &r)
	return r, err
}

func (c *Client) RestoreAction(actionID int64) error {
	return c.postJSON("/api/v1/actions/restore", map[string]any{
		"action_id": actionID,
	}, nil)
}

func (c *Client) ActionHistory(limit int) ([]ActionLog, error) {
	var r struct {
		Actions []ActionLog `json:"actions"`
	}
	err := c.getJSON(fmt.Sprintf("/api/v1/actions/history?limit=%d", limit), &r)
	return r.Actions, err
}
