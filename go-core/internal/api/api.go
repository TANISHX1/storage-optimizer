package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"dentry/go-core/internal/action"
	"dentry/go-core/internal/db"
	"dentry/go-core/internal/dedup"
	"dentry/go-core/internal/ml"
	"dentry/go-core/internal/models"
	"dentry/go-core/internal/scanner"
	"dentry/go-core/internal/stale"
)

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// DefaultSocketPath returns the standard per-user Unix domain socket path.
func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "dentry.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("dentry-%d.sock", os.Getuid()))
}

// Config controls server transport listeners.
type Config struct {
	SocketPath string // Unix domain socket path (default: DefaultSocketPath())
	TCPAddr    string // Optional dev TCP address (e.g. "127.0.0.1:8080"); empty = disabled
}

// Server manages HTTP routing over Unix domain socket (and optional dev TCP),
// middleware, database access, and background scan lifecycle.
type Server struct {
	db          *db.DB
	cfg         Config
	httpServer  *http.Server
	scanMu      sync.RWMutex
	currentScan *models.ScanStatus
	baseCtx     context.Context
	baseCancel  context.CancelFunc
	scanWg      sync.WaitGroup
}

// New creates a new API server using Config (HTTP-over-UDS by default).
func New(database *db.DB, cfg Config) *Server {
	if cfg.SocketPath == "" && cfg.TCPAddr == "" {
		cfg.SocketPath = DefaultSocketPath()
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		db:          database,
		cfg:         cfg,
		currentScan: &models.ScanStatus{Status: "idle"},
		baseCtx:     baseCtx,
		baseCancel:  baseCancel,
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)

	handler := s.loggingMiddleware(s.recoveryMiddleware(mux))
	s.httpServer = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return s
}

// Handler returns the configured HTTP handler (useful for httptest).
func (s *Server) Handler() http.Handler {
	return s.httpServer.Handler
}

// Start listens on the configured Unix domain socket (0600 perms) and optional TCP address,
// blocking until ctx is canceled.
func (s *Server) Start(ctx context.Context) error {
	errChan := make(chan error, 2)
	var listeners []net.Listener

	if s.cfg.SocketPath != "" {
		ln, err := listenUnixSocket(s.cfg.SocketPath)
		if err != nil {
			return err
		}
		listeners = append(listeners, ln)
		defer func() {
			_ = os.Remove(s.cfg.SocketPath)
		}()
		log.Printf("[API] Listening on Unix socket: %s (mode 0600)\n", s.cfg.SocketPath)
	}

	if s.cfg.TCPAddr != "" {
		ln, err := net.Listen("tcp", s.cfg.TCPAddr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("failed to listen on TCP %q: %w", s.cfg.TCPAddr, err)
		}
		listeners = append(listeners, ln)
		log.Printf("[API] Dev TCP listener active on http://%s (opt-in)\n", s.cfg.TCPAddr)
	}

	for _, ln := range listeners {
		go func(l net.Listener) {
			if err := s.httpServer.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errChan <- err
			}
		}(ln)
	}

	// Background coalesced cache warmer: keeps startup instant (no pre-calc on boot)
	// and rebuilds summaries automatically in the background after mutations.
	s.scanWg.Add(1)
	go func() {
		defer s.scanWg.Done()
		s.db.StartCacheWarmer(s.baseCtx)
	}()

	select {
	case <-ctx.Done():
		log.Println("[API] Shutting down server gracefully...")
		s.baseCancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := s.httpServer.Shutdown(shutdownCtx)
		s.scanWg.Wait()
		return err
	case err := <-errChan:
		s.baseCancel()
		s.scanWg.Wait()
		return fmt.Errorf("HTTP server error: %w", err)
	}
}

func listenUnixSocket(sockPath string) (net.Listener, error) {
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create socket dir %q: %w", dir, err)
	}

	// Refuse to clobber a socket that already has an active listener.
	if _, err := os.Stat(sockPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("another dentry daemon is already listening on %s", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, fmt.Errorf("failed to remove stale socket %q: %w", sockPath, err)
		}
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on unix socket %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("failed to chmod socket %q: %w", sockPath, err)
	}
	return ln, nil
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", s.handleHealth)
	mux.HandleFunc("/api/v1/stats", s.handleStats)
	mux.HandleFunc("/api/v1/roots", s.handleRoots)

	mux.HandleFunc("/api/v1/scan", s.handleScan)
	mux.HandleFunc("/api/v1/scan/status", s.handleScanStatus)

	mux.HandleFunc("/api/v1/files/duplicates/breakdown", s.handleDuplicatesBreakdown)
	mux.HandleFunc("/api/v1/files/duplicates/rehash", s.handleDuplicatesRehash)
	mux.HandleFunc("/api/v1/files/duplicates", s.handleDuplicates)

	mux.HandleFunc("/api/v1/files/stale/breakdown", s.handleStaleBreakdown)
	mux.HandleFunc("/api/v1/files/stale", s.handleStale)

	mux.HandleFunc("/api/v1/files/browse", s.handleBrowse)
	mux.HandleFunc("/api/v1/snapshots", s.handleSnapshots)

	// Native Go ML endpoints (replacing python-layer/)
	mux.HandleFunc("/api/v1/forecast", s.handleForecast)
	mux.HandleFunc("/api/v1/analysis", s.handleAnalysis)

	mux.HandleFunc("/api/v1/actions/history", s.handleActionHistory)
	mux.HandleFunc("/api/v1/actions/restore", s.handleActionRestore)
	mux.HandleFunc("/api/v1/actions", s.handleActions)
}

func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid JSON request body: %v", err))
		return false
	}
	return true
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":    "healthy",
		"service":   "dentry-core",
		"version":   "2.0.0",
		"transport": "unix",
		"timestamp": time.Now().UTC(),
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	stats, err := s.db.GetStorageStats(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to query storage stats: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, stats)
}

func (s *Server) handleRoots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	roots, err := s.db.GetScannedRoots(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to query roots: %v", err))
		return
	}
	if roots == nil {
		roots = []string{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"roots": roots})
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var req models.ScanRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Path == "" {
		s.writeError(w, http.StatusBadRequest, "Missing required field: 'path'")
		return
	}

	targetPath := req.Path
	if strings.HasPrefix(targetPath, "~") {
		if homeDir, err := os.UserHomeDir(); err == nil {
			targetPath = filepath.Join(homeDir, strings.TrimPrefix(targetPath, "~"))
		}
	}
	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid path %q: %v", req.Path, err))
		return
	}
	info, err := os.Stat(absPath)
	if err != nil || !info.IsDir() {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Path %q does not exist or is not a directory", absPath))
		return
	}

	if req.Workers <= 0 {
		req.Workers = runtime.NumCPU()
	}

	s.scanMu.Lock()
	if s.currentScan != nil && s.currentScan.Status == "scanning" {
		active := s.currentScan.TargetPath
		s.scanMu.Unlock()
		s.writeError(w, http.StatusConflict, fmt.Sprintf("A scan is already in progress for %q", active))
		return
	}
	startTime := time.Now()
	s.currentScan = &models.ScanStatus{
		Status:     "scanning",
		TargetPath: absPath,
		StartedAt:  startTime,
	}
	s.scanMu.Unlock()

	s.scanWg.Add(1)
	go s.executeBackgroundScan(absPath, req.Workers, req.NoPrune, req.Full)

	s.writeJSON(w, http.StatusAccepted, map[string]any{
		"status":      "scanning",
		"target_path": absPath,
		"started_at":  startTime,
		"workers":     req.Workers,
	})
}

func (s *Server) executeBackgroundScan(targetPath string, workers int, noPrune bool, forceRehash bool) {
	defer s.scanWg.Done()
	ctx := s.baseCtx

	metaChan := make(chan models.FileMetadata, 4096)
	errChan := make(chan error, 16)

	errDone := make(chan struct{})
	go func() {
		defer close(errDone)
		for err := range errChan {
			log.Printf("[API Scan] DB batch write error: %v\n", err)
		}
	}()

	writerDone := make(chan struct{})
	go func() {
		s.db.BatchWriter(ctx, metaChan, 500, 50*time.Millisecond, errChan)
		close(writerDone)
	}()

	scn := scanner.New(scanner.ScanConfig{
		RootPath:      targetPath,
		NumWorkers:    workers,
		ChannelBuffer: 4096,
		ProgressFunc: func(p scanner.Stats) {
			s.scanMu.Lock()
			if s.currentScan != nil && s.currentScan.Status == "scanning" {
				s.currentScan.FilesScanned = p.FilesScanned
				s.currentScan.DirsScanned = p.DirsScanned
				s.currentScan.TotalBytes = p.TotalBytes
			}
			s.scanMu.Unlock()
		},
	})

	stats, scanErr := scn.Scan(ctx, metaChan)
	close(metaChan)
	<-writerDone
	close(errChan)
	<-errDone

	var prunedCount int64
	if !noPrune && scanErr == nil {
		if pCount, err := s.db.PruneDeletedFiles(ctx, targetPath, stats.ScanStart); err != nil {
			log.Printf("[API Scan] Pruning error: %v\n", err)
		} else {
			prunedCount = pCount
		}
	}

	var snapshotID int64
	if scanErr == nil {
		if id, err := s.db.RecordSnapshot(ctx, targetPath, stats.FilesScanned, stats.TotalBytes); err != nil {
			log.Printf("[API Scan] Snapshot recording error: %v\n", err)
		} else {
			snapshotID = id
		}

		staleEngine := stale.New(s.db, stale.Config{NumWorkers: workers})
		if _, err := staleEngine.ComputeAndPersistScores(ctx); err != nil {
			log.Printf("[API Scan] Staleness score error: %v\n", err)
		}

		dedupEngine := dedup.New(s.db, dedup.Config{NumWorkers: workers, ForceRehash: forceRehash})
		if _, err := dedupEngine.Execute(ctx); err != nil {
			log.Printf("[API Scan] Dedup clustering error: %v\n", err)
		}
	}

	completedAt := time.Now()
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if scanErr != nil {
		s.currentScan.Status = "failed"
		s.currentScan.Error = scanErr.Error()
		s.currentScan.CompletedAt = &completedAt
		return
	}
	s.currentScan.Status = "completed"
	s.currentScan.FilesScanned = stats.FilesScanned
	s.currentScan.DirsScanned = stats.DirsScanned
	s.currentScan.TotalBytes = stats.TotalBytes
	s.currentScan.PrunedRows = prunedCount
	s.currentScan.SnapshotID = snapshotID
	s.currentScan.CompletedAt = &completedAt
}

func (s *Server) handleScanStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	s.scanMu.RLock()
	statusCopy := *s.currentScan
	s.scanMu.RUnlock()
	s.writeJSON(w, http.StatusOK, statusCopy)
}

func (s *Server) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	page := queryInt(r, "page", 1, 1)
	limit := queryInt(r, "limit", 50, 1)

	engine := dedup.New(s.db, dedup.Config{NumWorkers: runtime.NumCPU()})
	report, err := engine.GetDuplicatesReportPaginated(r.Context(), page, limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Duplicate query failed: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleDuplicatesRehash(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	workers := queryInt(r, "workers", runtime.NumCPU(), 1)
	engine := dedup.New(s.db, dedup.Config{NumWorkers: workers, ForceRehash: true})
	report, err := engine.Execute(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Duplicate rehash failed: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleDuplicatesBreakdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	resp, err := s.db.GetDuplicateBreakdown(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get duplicates breakdown: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStale(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	days := queryInt(r, "days", 30, 0)
	minScore := 0.05
	if sStr := r.URL.Query().Get("min_score"); sStr != "" {
		if v, err := strconv.ParseFloat(sStr, 64); err == nil && v >= 0 {
			minScore = v
		}
	}
	page := queryInt(r, "page", 1, 1)
	limit := queryInt(r, "limit", 50, 1)

	engine := stale.New(s.db, stale.Config{NumWorkers: runtime.NumCPU()})
	report, err := engine.FindStaleFilesPaginated(r.Context(), days, minScore, page, limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Staleness query failed: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleStaleBreakdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	resp, err := s.db.GetStaleBreakdown(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get stale breakdown: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	dirPath := r.URL.Query().Get("path")
	if dirPath == "" {
		s.writeError(w, http.StatusBadRequest, "Missing required query parameter: 'path'")
		return
	}
	cleanDir := filepath.Clean(dirPath)

	roots, err := s.db.GetScannedRoots(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to validate browse path: %v", err))
		return
	}
	allowed := false
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		if cleanDir == cleanRoot || strings.HasPrefix(cleanDir, cleanRoot+"/") {
			allowed = true
			break
		}
	}
	if !allowed {
		s.writeError(w, http.StatusForbidden, "Requested path is outside indexed scan roots")
		return
	}

	resp, err := s.db.BrowseDirectory(r.Context(), cleanDir)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to browse directory: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	limit := queryInt(r, "limit", 50, 1)
	rootFilter := r.URL.Query().Get("root")

	var (
		snapshots []models.ScanSnapshot
		err       error
	)
	if rootFilter != "" {
		snapshots, err = s.db.GetSnapshotsByRoot(r.Context(), rootFilter, limit)
	} else {
		snapshots, err = s.db.GetSnapshots(r.Context(), limit)
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to query snapshots: %v", err))
		return
	}
	if snapshots == nil {
		snapshots = []models.ScanSnapshot{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(snapshots),
		"snapshots":   snapshots,
	})
}

func (s *Server) handleForecast(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	root := r.URL.Query().Get("root")
	days := queryInt(r, "days", ml.DefaultForecastDays, 1)

	var (
		snaps []models.ScanSnapshot
		err   error
	)
	if root != "" {
		snaps, err = s.db.GetSnapshotsByRoot(r.Context(), root, 1000)
	} else {
		snaps, err = s.db.GetSnapshots(r.Context(), 1000)
		if len(snaps) > 0 {
			root = snaps[len(snaps)-1].RootPath
		}
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load snapshots: %v", err))
		return
	}
	res := ml.RunForecast(snaps, root, days, 3)
	s.writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAnalysis(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	root := r.URL.Query().Get("root")
	days := queryInt(r, "days", ml.CapacityForecastDays, 1)
	staleDays := queryInt(r, "stale_days", 30, 1)

	stats, err := s.db.GetStorageStats(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to query stats: %v", err))
		return
	}

	var snaps []models.ScanSnapshot
	if root != "" {
		snaps, err = s.db.GetSnapshotsByRoot(r.Context(), root, 1000)
	} else {
		snaps, err = s.db.GetSnapshots(r.Context(), 1000)
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to load snapshots: %v", err))
		return
	}

	report := ml.Analyze(stats, snaps, root, days, staleDays)
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleActionHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	limit := queryInt(r, "limit", 50, 1)
	logs, err := s.db.GetActionLogs(r.Context(), limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to query action logs: %v", err))
		return
	}
	if logs == nil {
		logs = []models.ActionLog{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(logs),
		"actions":     logs,
	})
}

func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var req models.ActionRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		s.writeError(w, http.StatusBadRequest, "No file IDs provided for action execution")
		return
	}
	engine := action.New(s.db)
	resp, err := engine.Execute(r.Context(), req)
	if err != nil {
		if resp == nil {
			s.writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.writeJSON(w, http.StatusUnprocessableEntity, resp)
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleActionRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var actionID int64
	if qID := r.URL.Query().Get("id"); qID != "" {
		if val, err := strconv.ParseInt(qID, 10, 64); err == nil {
			actionID = val
		}
	}
	if actionID == 0 && r.Body != nil {
		var req struct {
			ActionID int64 `json:"action_id"`
		}
		if !s.decodeJSON(w, r, &req) {
			return
		}
		actionID = req.ActionID
	}
	if actionID <= 0 {
		s.writeError(w, http.StatusBadRequest, "Missing or invalid 'action_id'")
		return
	}

	engine := action.New(s.db)
	restoredLog, err := engine.Restore(r.Context(), actionID)
	if err != nil {
		s.writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("Restore failed: %v", err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"message":       fmt.Sprintf("Successfully restored %s", restoredLog.FilePath),
		"restored_path": restoredLog.FilePath,
		"restored":      restoredLog,
	})
}

func queryInt(r *http.Request, name string, fallback int, min int) int {
	s := r.URL.Query().Get(name)
	if s == "" {
		return fallback
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < min {
		return fallback
	}
	return v
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.code = code
	sr.ResponseWriter.WriteHeader(code)
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sr, r)
		log.Printf("[HTTP] %d %s %s (%s)\n", sr.code, r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[PANIC RECOVERED] %v\n", rec)
				s.writeError(w, http.StatusInternalServerError, "Internal server error occurred")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("[API] Failed to encode JSON response: %v\n", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, statusCode int, message string) {
	s.writeJSON(w, statusCode, map[string]any{
		"error":       message,
		"status_code": statusCode,
		"timestamp":   time.Now().UTC(),
	})
}
