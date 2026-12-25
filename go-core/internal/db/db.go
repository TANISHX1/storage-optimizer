package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"dentry/go-core/internal/models"
)

// ============================================================================
// SQLITE SINGLE-WRITER STORAGE ENGINE (OPTIMIZED WAL MODE & INDEXED QUERIES)
//
// SYSTEMS & CONCURRENCY OPTIMIZATIONS:
// 1. WAL Mode & Zero Reader Blocking:
//    - SQLite WAL (Write-Ahead Logging) enables concurrent readers without waiting for writers.
//    - Busy timeout is set to 5000ms to eliminate locking contention.
//
// 2. Hash & Duplicate Cluster Precomputation:
//    - Dedup groups are indexed via `duplicate_group_id` column.
//    - Duplicate queries are single-query indexed lookups, completely eliminating N+1 overhead.
//
// 3. Fast Stale and Directory Browse Indexing:
//    - Staleness queries use LIMIT/OFFSET server-side pagination with composite index filtering.
//    - `parent_path` allows instantaneous lazy loading of directory hierarchies.
// ============================================================================

// DB wraps the SQL connection pool and lifecycle controls.
type DB struct {
	Conn  *sql.DB
	path  string
	mu    sync.RWMutex
	cache summaryCache
}

// Open initializes the SQLite database, applies performance PRAGMAs,
// and ensures the schema from schema.sql is executed.
func Open(dbPath string, schemaPath string) (*DB, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create db directory %q: %w", dir, err)
	}

	conn, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite db at %q: %w", dbPath, err)
	}

	conn.SetMaxOpenConns(10)
	conn.SetMaxIdleConns(5)
	conn.SetConnMaxLifetime(time.Hour)

	db := &DB{
		Conn: conn,
		path: dbPath,
	}
	db.cache.init()

	if err := db.applyPragmas(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to apply database pragmas: %w", err)
	}

	if err := db.applySchema(schemaPath); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to apply database schema: %w", err)
	}

	if err := db.runMigrations(context.Background()); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to run database migrations: %w", err)
	}

	return db, nil
}

const currentSchemaVersion = 2

func (d *DB) runMigrations(ctx context.Context) error {
	var version int
	if err := d.Conn.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&version); err != nil {
		return fmt.Errorf("failed to read PRAGMA user_version: %w", err)
	}
	if version >= currentSchemaVersion {
		return nil
	}

	// Ensure v2 schema structures exist before migrating old databases.
	if _, err := d.Conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS dirs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			path TEXT NOT NULL UNIQUE
		);
		CREATE TABLE IF NOT EXISTS duplicate_groups (
			content_hash TEXT NOT NULL,
			file_size INTEGER NOT NULL,
			copy_count INTEGER NOT NULL,
			unique_inodes INTEGER NOT NULL,
			wasted_bytes INTEGER NOT NULL,
			PRIMARY KEY (content_hash, file_size)
		);
		CREATE INDEX IF NOT EXISTS idx_dup_groups_wasted ON duplicate_groups(wasted_bytes DESC, file_size DESC);
	`); err != nil {
		return fmt.Errorf("failed creating v2 tables: %w", err)
	}
	if err := d.ensureColumn(ctx, "files", "dir_id", "INTEGER REFERENCES dirs(id)"); err != nil {
		return err
	}

	hasLegacyParent := d.columnExists(ctx, "files", "parent_path")

	if version < 1 {
		// One-time v1 duplicate_group_id backfill for pre-v1 databases.
		d.mu.RLock()
		var unassignedDups int
		_ = d.Conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM files WHERE duplicate_group_id IS NULL AND content_hash IS NOT NULL AND content_hash != ''").Scan(&unassignedDups)
		d.mu.RUnlock()
		if unassignedDups > 0 {
			if err := d.AssignDuplicateGroups(ctx); err != nil {
				return fmt.Errorf("duplicate_group_id backfill failed: %w", err)
			}
		}
	}

	if version < 2 {
		// Opt 1: Drop dead composite indexes verified unused by EXPLAIN QUERY PLAN.
		for _, idx := range []string{"idx_files_dup_ext", "idx_files_stale_score_ext", "idx_files_parent"} {
			if _, err := d.Conn.ExecContext(ctx, "DROP INDEX IF EXISTS "+idx+";"); err != nil {
				return fmt.Errorf("failed dropping index %s: %w", idx, err)
			}
		}

		// Opt 3: Normalize parent_path strings into dirs(id, path) + files.dir_id.
		if err := d.migrateDirsFromLegacy(ctx, hasLegacyParent); err != nil {
			return fmt.Errorf("dirs normalization migration failed: %w", err)
		}
		if _, err := d.Conn.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_files_dir_id ON files(dir_id);"); err != nil {
			return fmt.Errorf("failed creating idx_files_dir_id: %w", err)
		}

		// Opt 2: Populate materialized duplicate_groups summary table.
		if err := d.AssignDuplicateGroups(ctx); err != nil {
			return fmt.Errorf("duplicate_groups build failed: %w", err)
		}

		// Drop legacy repeated parent_path text column when present (SQLite >= 3.35).
		if hasLegacyParent {
			if _, err := d.Conn.ExecContext(ctx, "ALTER TABLE files DROP COLUMN parent_path;"); err != nil {
				return fmt.Errorf("failed dropping legacy parent_path column: %w", err)
			}
		}

		if _, err := d.Conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d;", currentSchemaVersion)); err != nil {
			return fmt.Errorf("failed to update PRAGMA user_version: %w", err)
		}

		// Reclaim dropped column/index space and truncate WAL once after upgrade.
		if hasLegacyParent {
			_, _ = d.Conn.ExecContext(ctx, "VACUUM;")
			_, _ = d.Conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);")
		}
	}

	return nil
}

func (d *DB) columnExists(ctx context.Context, table string, col string) bool {
	rows, err := d.Conn.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil && name == col {
			return true
		}
	}
	return false
}

func (d *DB) ensureColumn(ctx context.Context, table, col, def string) error {
	if d.columnExists(ctx, table, col) {
		return nil
	}
	_, err := d.Conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", table, col, def))
	if err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return fmt.Errorf("failed adding column %s.%s: %w", table, col, err)
	}
	return nil
}

func (d *DB) migrateDirsFromLegacy(ctx context.Context, hasLegacyParent bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if hasLegacyParent {
		// Insert distinct existing parent_path values into dirs.
		if _, err := d.Conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO dirs(path)
			SELECT DISTINCT parent_path FROM files
			WHERE parent_path IS NOT NULL AND parent_path != '';
		`); err != nil {
			return err
		}
		if _, err := d.Conn.ExecContext(ctx, `
			UPDATE files SET dir_id = (SELECT d.id FROM dirs d WHERE d.path = files.parent_path)
			WHERE dir_id IS NULL AND parent_path IS NOT NULL AND parent_path != '';
		`); err != nil {
			return err
		}
	}

	// Fill any remaining rows missing dir_id by deriving filepath.Dir(path).
	rows, err := d.Conn.QueryContext(ctx, "SELECT id, path FROM files WHERE dir_id IS NULL")
	if err != nil {
		return err
	}
	type item struct {
		id   int64
		path string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.path); err == nil {
			items = append(items, it)
		}
	}
	rows.Close()
	if len(items) == 0 {
		return nil
	}

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	insDir, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO dirs(path) VALUES (?)")
	if err != nil {
		return err
	}
	defer insDir.Close()
	getDir, err := tx.PrepareContext(ctx, "SELECT id FROM dirs WHERE path = ?")
	if err != nil {
		return err
	}
	defer getDir.Close()
	updFile, err := tx.PrepareContext(ctx, "UPDATE files SET dir_id = ? WHERE id = ?")
	if err != nil {
		return err
	}
	defer updFile.Close()

	cache := make(map[string]int64, 1024)
	for _, it := range items {
		parent := filepath.Dir(filepath.Clean(it.path))
		dirID, ok := cache[parent]
		if !ok {
			if _, err := insDir.ExecContext(ctx, parent); err != nil {
				return err
			}
			if err := getDir.QueryRowContext(ctx, parent).Scan(&dirID); err != nil {
				return err
			}
			cache[parent] = dirID
		}
		if _, err := updFile.ExecContext(ctx, dirID, it.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) applyPragmas() error {
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA cache_size = -64000;", // 64 MB page cache in memory
		"PRAGMA foreign_keys = ON;",
		"PRAGMA temp_store = MEMORY;",
	}

	for _, pragma := range pragmas {
		if _, err := d.Conn.Exec(pragma); err != nil {
			return fmt.Errorf("pragma error %q: %w", pragma, err)
		}
	}
	return nil
}

func (d *DB) applySchema(schemaPath string) error {
	var schemaSQL string
	if schemaPath != "" {
		if data, err := os.ReadFile(schemaPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			schemaSQL = string(data)
		}
	}

	// Ensure base tables exist (using canonical schema.sql when provided).
	baseSQL := `
	CREATE TABLE IF NOT EXISTS dirs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		path TEXT NOT NULL UNIQUE
	);
	CREATE TABLE IF NOT EXISTS files (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		path TEXT NOT NULL UNIQUE,
		size INTEGER NOT NULL,
		mtime INTEGER NOT NULL,
		atime INTEGER,
		inode INTEGER,
		dev INTEGER DEFAULT 0,
		extension TEXT,
		content_hash TEXT,
		duplicate_group_id TEXT,
		dir_id INTEGER REFERENCES dirs(id),
		staleness_score REAL,
		is_system INTEGER DEFAULT 0,
		category TEXT DEFAULT 'user',
		last_scanned_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS duplicate_groups (
		content_hash TEXT NOT NULL,
		file_size INTEGER NOT NULL,
		copy_count INTEGER NOT NULL,
		unique_inodes INTEGER NOT NULL,
		wasted_bytes INTEGER NOT NULL,
		PRIMARY KEY (content_hash, file_size)
	);
	CREATE TABLE IF NOT EXISTS scan_snapshots (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		scanned_at INTEGER NOT NULL,
		root_path TEXT NOT NULL,
		total_files INTEGER,
		total_bytes INTEGER
	);
	CREATE TABLE IF NOT EXISTS actions_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		file_path TEXT NOT NULL,
		action_mode TEXT NOT NULL,
		trashed_to_path TEXT,
		file_size INTEGER,
		status TEXT DEFAULT 'completed',
		performed_at INTEGER NOT NULL,
		restored_at INTEGER
	);
	`
	if _, err := d.Conn.Exec(baseSQL); err != nil {
		return fmt.Errorf("failed to create base tables: %w", err)
	}

	// Safe idempotent migrations for existing database files.
	migrations := []string{
		"ALTER TABLE files ADD COLUMN is_system INTEGER DEFAULT 0;",
		"ALTER TABLE files ADD COLUMN category TEXT DEFAULT 'user';",
		"ALTER TABLE files ADD COLUMN duplicate_group_id TEXT;",
		"ALTER TABLE files ADD COLUMN dir_id INTEGER REFERENCES dirs(id);",
		"ALTER TABLE files ADD COLUMN dev INTEGER DEFAULT 0;",
		"ALTER TABLE actions_log ADD COLUMN status TEXT DEFAULT 'completed';",
		"ALTER TABLE actions_log ADD COLUMN restored_at INTEGER;",
	}
	for _, m := range migrations {
		if _, err := d.Conn.Exec(m); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migration failed %q: %w", m, err)
		}
	}

	indexSQL := `
	CREATE INDEX IF NOT EXISTS idx_files_size ON files(size);
	CREATE INDEX IF NOT EXISTS idx_files_hash ON files(content_hash);
	CREATE INDEX IF NOT EXISTS idx_files_dup_group ON files(duplicate_group_id);
	CREATE INDEX IF NOT EXISTS idx_files_dir_id ON files(dir_id);
	CREATE INDEX IF NOT EXISTS idx_files_mtime ON files(mtime);
	CREATE INDEX IF NOT EXISTS idx_files_staleness ON files(staleness_score);
	CREATE INDEX IF NOT EXISTS idx_files_category ON files(category);
	CREATE INDEX IF NOT EXISTS idx_dup_groups_wasted ON duplicate_groups(wasted_bytes DESC, file_size DESC);
	CREATE INDEX IF NOT EXISTS idx_snapshots_scanned_at ON scan_snapshots(scanned_at);
	CREATE INDEX IF NOT EXISTS idx_snapshots_root ON scan_snapshots(root_path);
	CREATE INDEX IF NOT EXISTS idx_actions_performed_at ON actions_log(performed_at);
	`
	if schemaSQL != "" {
		if _, err := d.Conn.Exec(schemaSQL); err != nil {
			return fmt.Errorf("failed to apply schema file %q: %w", schemaPath, err)
		}
		return nil
	}
	if _, err := d.Conn.Exec(indexSQL); err != nil {
		return fmt.Errorf("failed to apply schema indexes: %w", err)
	}

	return nil
}

// escapeLike escapes SQLite LIKE wildcards using '\' as the escape character.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (d *DB) Close() error {
	return d.Conn.Close()
}

func (d *DB) BatchWriter(
	ctx context.Context,
	inChan <-chan models.FileMetadata,
	batchSize int,
	flushInterval time.Duration,
	errChan chan<- error,
) {
	if batchSize <= 0 {
		batchSize = 500
	}
	if flushInterval <= 0 {
		flushInterval = 50 * time.Millisecond
	}

	buffer := make([]models.FileMetadata, 0, batchSize)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	flush := func(flushCtx context.Context) {
		if len(buffer) == 0 {
			return
		}
		if err := d.UpsertFileBatch(flushCtx, buffer); err != nil {
			select {
			case errChan <- err:
			default:
			}
		}
		buffer = buffer[:0]
	}

	for {
		select {
		case <-ctx.Done():
			// Use a fresh short-lived context so buffered records aren't dropped on cancellation.
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			flush(flushCtx)
			cancel()
			return

		case meta, ok := <-inChan:
			if !ok {
				flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				flush(flushCtx)
				cancel()
				return
			}
			buffer = append(buffer, meta)
			if len(buffer) >= batchSize {
				flush(ctx)
			}

		case <-ticker.C:
			flush(ctx)
		}
	}
}

// UpsertFileBatch performs incremental upserting.
// Automatically invalidates content_hash, duplicate_group_id, and staleness_score when mtime/size changes.
func (d *DB) UpsertFileBatch(ctx context.Context, files []models.FileMetadata) error {
	if len(files) == 0 {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin batch transaction: %w", err)
	}
	defer tx.Rollback()

	insDirStmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO dirs(path) VALUES (?)")
	if err != nil {
		return fmt.Errorf("failed to prepare dir insert statement: %w", err)
	}
	defer insDirStmt.Close()
	getDirStmt, err := tx.PrepareContext(ctx, "SELECT id FROM dirs WHERE path = ?")
	if err != nil {
		return fmt.Errorf("failed to prepare dir select statement: %w", err)
	}
	defer getDirStmt.Close()
	dirCache := make(map[string]int64, 64)

	query := `
	INSERT INTO files (
		path, size, mtime, atime, inode, dev, extension, content_hash, duplicate_group_id, dir_id, staleness_score, is_system, category, last_scanned_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(path) DO UPDATE SET
		content_hash = CASE 
			WHEN files.mtime != excluded.mtime OR files.size != excluded.size THEN NULL 
			ELSE files.content_hash 
		END,
		duplicate_group_id = CASE
			WHEN files.mtime != excluded.mtime OR files.size != excluded.size THEN NULL
			ELSE files.duplicate_group_id
		END,
		staleness_score = CASE
			WHEN files.mtime != excluded.mtime THEN NULL
			ELSE files.staleness_score
		END,
		size = excluded.size,
		mtime = excluded.mtime,
		atime = excluded.atime,
		inode = excluded.inode,
		dev = excluded.dev,
		extension = excluded.extension,
		dir_id = excluded.dir_id,
		is_system = excluded.is_system,
		category = excluded.category,
		last_scanned_at = excluded.last_scanned_at;
	`

	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to prepare upsert statement: %w", err)
	}
	defer stmt.Close()

	for _, f := range files {
		var contentHash, dupGroupID sql.NullString
		if f.ContentHash != "" {
			contentHash.String = f.ContentHash
			contentHash.Valid = true
		}
		if f.DuplicateGroupID != "" {
			dupGroupID.String = f.DuplicateGroupID
			dupGroupID.Valid = true
		}

		parentDir := f.ParentPath
		if parentDir == "" {
			parentDir = filepath.Dir(filepath.Clean(f.Path))
		}
		dirID, ok := dirCache[parentDir]
		if !ok {
			if _, err := insDirStmt.ExecContext(ctx, parentDir); err != nil {
				return fmt.Errorf("failed to insert dir %q: %w", parentDir, err)
			}
			if err := getDirStmt.QueryRowContext(ctx, parentDir).Scan(&dirID); err != nil {
				return fmt.Errorf("failed to resolve dir_id for %q: %w", parentDir, err)
			}
			dirCache[parentDir] = dirID
		}

		isSysInt := 0
		if f.IsSystem {
			isSysInt = 1
		}
		cat := string(f.Category)
		if cat == "" {
			cat = "user"
		}

		_, err := stmt.ExecContext(ctx,
			f.Path,
			f.Size,
			f.Mtime.Unix(),
			f.Atime.Unix(),
			f.Inode,
			f.Dev,
			f.Extension,
			contentHash,
			dupGroupID,
			dirID,
			f.StalenessScore,
			isSysInt,
			cat,
			f.LastScannedAt.Unix(),
		)
		if err != nil {
			return fmt.Errorf("failed to execute upsert for %q: %w", f.Path, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit batch transaction: %w", err)
	}
	d.invalidateCache()

	return nil
}

// PruneDeletedFiles detects and purges records in SQLite under rootPath that were deleted on disk.
// Filesystem os.Lstat calls run outside d.mu so concurrent readers aren't stalled.
func (d *DB) PruneDeletedFiles(ctx context.Context, rootPath string, scanStartTime time.Time) (int64, error) {
	cleanRoot := filepath.Clean(rootPath)
	likePrefix := escapeLike(cleanRoot) + "/%"

	type staleFile struct {
		ID   int64
		Path string
	}

	d.mu.RLock()
	query := `
	SELECT id, path FROM files
	WHERE (path = ? OR path LIKE ? ESCAPE '\') AND last_scanned_at < ?;
	`
	rows, err := d.Conn.QueryContext(ctx, query, cleanRoot, likePrefix, scanStartTime.Unix())
	if err != nil {
		d.mu.RUnlock()
		return 0, fmt.Errorf("failed to query stale deletion candidates: %w", err)
	}

	var candidates []staleFile
	for rows.Next() {
		var sf staleFile
		if err := rows.Scan(&sf.ID, &sf.Path); err != nil {
			rows.Close()
			d.mu.RUnlock()
			return 0, fmt.Errorf("failed to scan candidate stale file: %w", err)
		}
		candidates = append(candidates, sf)
	}
	rowsErr := rows.Err()
	rows.Close()
	d.mu.RUnlock()

	if rowsErr != nil {
		return 0, fmt.Errorf("failed iterating stale deletion candidates: %w", rowsErr)
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	// Run lstat outside any DB lock.
	var idsToDelete []int64
	for _, c := range candidates {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		_, err := os.Lstat(c.Path)
		if os.IsNotExist(err) {
			idsToDelete = append(idsToDelete, c.ID)
		}
	}

	if len(idsToDelete) == 0 {
		return 0, nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin pruning transaction: %w", err)
	}
	defer tx.Rollback()

	delStmt, err := tx.PrepareContext(ctx, "DELETE FROM files WHERE id = ?")
	if err != nil {
		return 0, fmt.Errorf("failed to prepare deletion statement: %w", err)
	}
	defer delStmt.Close()

	for _, id := range idsToDelete {
		if _, err := delStmt.ExecContext(ctx, id); err != nil {
			return 0, fmt.Errorf("failed to prune stale row ID %d: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit pruning transaction: %w", err)
	}
	d.invalidateCache()

	return int64(len(idsToDelete)), nil
}

// GetAllFiles retrieves all indexed files from SQLite.
func (d *DB) GetAllFiles(ctx context.Context) ([]models.FileMetadata, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `
	SELECT f.id, f.path, f.size, f.mtime, f.atime, f.inode, f.extension, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(d.path, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category, f.last_scanned_at
	FROM files f
	LEFT JOIN dirs d ON f.dir_id = d.id
	ORDER BY f.id ASC;
	`

	rows, err := d.Conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query all files: %w", err)
	}
	defer rows.Close()

	var results []models.FileMetadata
	for rows.Next() {
		var f models.FileMetadata
		var mtimeSec, atimeSec, scannedSec int64
		var contentHash, dupGroupID, parentPath, category string
		var isSysInt int

		err := rows.Scan(
			&f.ID,
			&f.Path,
			&f.Size,
			&mtimeSec,
			&atimeSec,
			&f.Inode,
			&f.Extension,
			&contentHash,
			&dupGroupID,
			&parentPath,
			&f.StalenessScore,
			&isSysInt,
			&category,
			&scannedSec,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan file row: %w", err)
		}

		f.Mtime = time.Unix(mtimeSec, 0)
		f.Atime = time.Unix(atimeSec, 0)
		f.LastScannedAt = time.Unix(scannedSec, 0)
		f.ContentHash = contentHash
		f.DuplicateGroupID = dupGroupID
		f.ParentPath = parentPath
		f.IsSystem = isSysInt == 1
		f.Category = models.FileCategory(category)

		results = append(results, f)
	}

	return results, rows.Err()
}

// GetCandidateSizeFiles retrieves all files whose size matches at least one other file (Pass 1 of dedup).
func (d *DB) GetCandidateSizeFiles(ctx context.Context) ([]models.FileMetadata, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `
	SELECT f.id, f.path, f.size, f.mtime, f.atime, f.inode, f.extension, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(d.path, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category, f.last_scanned_at
	FROM files f
	LEFT JOIN dirs d ON f.dir_id = d.id
	WHERE f.size > 0 AND f.size IN (
		SELECT size FROM files WHERE size > 0 GROUP BY size HAVING COUNT(*) > 1
	)
	ORDER BY f.size DESC, f.id ASC;
	`

	rows, err := d.Conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query size bucket candidates: %w", err)
	}
	defer rows.Close()

	var results []models.FileMetadata
	for rows.Next() {
		var f models.FileMetadata
		var mtimeSec, atimeSec, scannedSec int64
		var contentHash, dupGroupID, parentPath, category string
		var isSysInt int

		err := rows.Scan(
			&f.ID,
			&f.Path,
			&f.Size,
			&mtimeSec,
			&atimeSec,
			&f.Inode,
			&f.Extension,
			&contentHash,
			&dupGroupID,
			&parentPath,
			&f.StalenessScore,
			&isSysInt,
			&category,
			&scannedSec,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan file metadata row: %w", err)
		}

		f.Mtime = time.Unix(mtimeSec, 0)
		f.Atime = time.Unix(atimeSec, 0)
		f.LastScannedAt = time.Unix(scannedSec, 0)
		f.ContentHash = contentHash
		f.DuplicateGroupID = dupGroupID
		f.ParentPath = parentPath
		f.IsSystem = isSysInt == 1
		f.Category = models.FileCategory(category)

		results = append(results, f)
	}

	return results, rows.Err()
}

// BatchUpdateContentHashes updates content_hash for multiple files inside a single atomic transaction.
func (d *DB) BatchUpdateContentHashes(ctx context.Context, updates []models.FileHashUpdate) error {
	if len(updates) == 0 {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin hash update transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, "UPDATE files SET content_hash = ? WHERE id = ?")
	if err != nil {
		return fmt.Errorf("failed to prepare hash update statement: %w", err)
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.ContentHash, u.ID); err != nil {
			return fmt.Errorf("failed to update hash for file ID %d: %w", u.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	d.invalidateCache()
	return nil
}

// AssignDuplicateGroups updates duplicate_group_id and rebuilds the materialized duplicate_groups summary table atomically.
func (d *DB) AssignDuplicateGroups(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin duplicate assignment transaction: %w", err)
	}
	defer tx.Rollback()

	stmts := []string{
		`DELETE FROM duplicate_groups;`,
		`INSERT INTO duplicate_groups (content_hash, file_size, copy_count, unique_inodes, wasted_bytes)
			SELECT
				content_hash,
				size,
				COUNT(*) AS copy_count,
				COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) AS unique_inodes,
				CASE WHEN COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) > 1
				     THEN (COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END) - 1) * size
				     ELSE 0 END AS wasted_bytes
			FROM files
			WHERE content_hash IS NOT NULL AND content_hash != '' AND size > 0
			GROUP BY content_hash, size
			HAVING COUNT(*) > 1;`,
		`UPDATE files SET duplicate_group_id = NULL
			WHERE duplicate_group_id IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM duplicate_groups g
				WHERE g.content_hash = files.content_hash AND g.file_size = files.size
			  );`,
		`UPDATE files SET duplicate_group_id = content_hash
			WHERE content_hash IS NOT NULL AND content_hash != ''
			  AND EXISTS (
				SELECT 1 FROM duplicate_groups g
				WHERE g.content_hash = files.content_hash AND g.file_size = files.size
			  );`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("failed to assign duplicate group IDs: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	d.invalidateCache()
	return nil
}

func (d *DB) syncBackfillParentPaths(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	rows, err := d.Conn.QueryContext(ctx, "SELECT id, path FROM files WHERE parent_path IS NULL OR parent_path = ''")
	if err != nil {
		return err
	}

	type Item struct {
		id   int64
		path string
	}
	var items []Item
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.id, &it.path); err == nil {
			items = append(items, it)
		}
	}
	rows.Close()

	if len(items) == 0 {
		return nil
	}

	chunkSize := 2000
	for i := 0; i < len(items); i += chunkSize {
		end := i + chunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[i:end]

		tx, err := d.Conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}

		stmt, err := tx.PrepareContext(ctx, "UPDATE files SET parent_path = ? WHERE id = ?")
		if err != nil {
			tx.Rollback()
			return err
		}

		for _, it := range chunk {
			parent := filepath.Dir(it.path)
			_, _ = stmt.ExecContext(ctx, parent, it.id)
		}
		stmt.Close()
		_ = tx.Commit()
	}

	return nil
}

// BatchUpdateStalenessScores updates staleness_score for multiple files inside a single atomic transaction.
func (d *DB) BatchUpdateStalenessScores(ctx context.Context, updates []models.FileStalenessUpdate) error {
	if len(updates) == 0 {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin staleness score transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, "UPDATE files SET staleness_score = ? WHERE id = ?")
	if err != nil {
		return fmt.Errorf("failed to prepare staleness update statement: %w", err)
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.StalenessScore, u.ID); err != nil {
			return fmt.Errorf("failed to update staleness score for file ID %d: %w", u.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	d.invalidateCache()
	return nil
}

// GetStaleFilesPaginated queries SQLite for stale files with SQL LIMIT and OFFSET (Fix 5).
func (d *DB) GetStaleFilesPaginated(ctx context.Context, minDays int, minScore float64, page int, limit int) (files []models.FileMetadata, totalFiles int, totalBytes int64, err error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if page <= 0 {
		page = 1
	}
	if limit <= 0 {
		limit = 50
	}
	offset := (page - 1) * limit

	cutoffSec := time.Now().AddDate(0, 0, -minDays).Unix()

	// Query aggregate totals for stale files
	countQuery := `
	SELECT COUNT(*), COALESCE(SUM(size), 0)
	FROM files
	WHERE mtime <= ? AND staleness_score >= ?;
	`
	row := d.Conn.QueryRowContext(ctx, countQuery, cutoffSec, minScore)
	if err := row.Scan(&totalFiles, &totalBytes); err != nil {
		return nil, 0, 0, fmt.Errorf("failed to count stale files: %w", err)
	}

	if totalFiles == 0 {
		return []models.FileMetadata{}, 0, 0, nil
	}

	query := `
	SELECT f.id, f.path, f.size, f.mtime, f.atime, f.inode, f.extension, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(d.path, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category, f.last_scanned_at
	FROM files f
	LEFT JOIN dirs d ON f.dir_id = d.id
	WHERE f.mtime <= ? AND f.staleness_score >= ?
	ORDER BY f.staleness_score DESC, f.size DESC
	LIMIT ? OFFSET ?;
	`

	rows, err := d.Conn.QueryContext(ctx, query, cutoffSec, minScore, limit, offset)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed to query stale files page: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var f models.FileMetadata
		var mtimeSec, atimeSec, scannedSec int64
		var hash, dupGroup, parentPath, category string
		var isSysInt int

		err := rows.Scan(
			&f.ID,
			&f.Path,
			&f.Size,
			&mtimeSec,
			&atimeSec,
			&f.Inode,
			&f.Extension,
			&hash,
			&dupGroup,
			&parentPath,
			&f.StalenessScore,
			&isSysInt,
			&category,
			&scannedSec,
		)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("failed to scan stale file row: %w", err)
		}

		f.Mtime = time.Unix(mtimeSec, 0)
		f.Atime = time.Unix(atimeSec, 0)
		f.LastScannedAt = time.Unix(scannedSec, 0)
		f.ContentHash = hash
		f.DuplicateGroupID = dupGroup
		f.ParentPath = parentPath
		f.IsSystem = isSysInt == 1
		f.Category = models.FileCategory(category)

		files = append(files, f)
	}

	return files, totalFiles, totalBytes, rows.Err()
}

// GetStaleFiles queries SQLite for files untouched for at least minDays, filtered and sorted by staleness_score.
func (d *DB) GetStaleFiles(ctx context.Context, minDays int, minScore float64, limit int) ([]models.FileMetadata, error) {
	files, _, _, err := d.GetStaleFilesPaginated(ctx, minDays, minScore, 1, limit)
	return files, err
}

// GetDuplicateGroupsPaginated queries SQLite for duplicate clusters with pagination, avoiding N+1 queries (Fix 3 & Fix 5).
func (d *DB) GetDuplicateGroupsPaginated(ctx context.Context, page int, limit int) (groups []models.DuplicateGroup, totalGroups int, totalDupFiles int, totalWastedBytes int64, err error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if page <= 0 {
		page = 1
	}
	if limit <= 0 {
		limit = 50
	}
	offset := (page - 1) * limit

	// Step 1: Query aggregate stats directly from materialized duplicate_groups summary table.
	statsQuery := `
	SELECT COUNT(*), COALESCE(SUM(wasted_bytes), 0), COALESCE(SUM(copy_count), 0)
	FROM duplicate_groups;
	`
	row := d.Conn.QueryRowContext(ctx, statsQuery)
	if err := row.Scan(&totalGroups, &totalWastedBytes, &totalDupFiles); err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to count duplicate groups: %w", err)
	}

	if totalGroups == 0 {
		return []models.DuplicateGroup{}, 0, 0, 0, nil
	}

	// Step 2: Fetch the top page using idx_dup_groups_wasted (no temp B-trees!).
	pageQuery := `
	SELECT content_hash, file_size, copy_count, wasted_bytes
	FROM duplicate_groups
	ORDER BY wasted_bytes DESC, file_size DESC
	LIMIT ? OFFSET ?;
	`
	rows, err := d.Conn.QueryContext(ctx, pageQuery, limit, offset)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to query page of duplicate groups: %w", err)
	}
	defer rows.Close()

	var groupIDs []string
	groupMap := make(map[string]*models.DuplicateGroup)

	for rows.Next() {
		var g models.DuplicateGroup
		if err := rows.Scan(&g.ContentHash, &g.FileSize, &g.DuplicateCount, &g.WastedBytes); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("failed to scan duplicate group row: %w", err)
		}
		if g.WastedBytes < 0 {
			g.WastedBytes = 0
		}
		g.Files = make([]models.FileMetadata, 0, g.DuplicateCount)
		groupIDs = append(groupIDs, g.ContentHash)
		groupMap[g.ContentHash] = &g
	}
	rows.Close()

	if len(groupIDs) == 0 {
		return []models.DuplicateGroup{}, totalGroups, totalDupFiles, totalWastedBytes, nil
	}

	// Step 3: Fetch all files belonging to these group IDs in a SINGLE indexed query (NO N+1)
	placeholders := make([]string, len(groupIDs))
	args := make([]interface{}, len(groupIDs))
	for i, id := range groupIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	filesQuery := fmt.Sprintf(`
	SELECT f.id, f.path, f.size, f.mtime, f.atime, f.inode, f.extension, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(d.path, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category, f.last_scanned_at
	FROM files f
	LEFT JOIN dirs d ON f.dir_id = d.id
	WHERE f.duplicate_group_id IN (%s)
	ORDER BY f.size DESC, f.duplicate_group_id, f.id ASC;
	`, strings.Join(placeholders, ","))

	fRows, err := d.Conn.QueryContext(ctx, filesQuery, args...)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to query duplicate files batch: %w", err)
	}
	defer fRows.Close()

	for fRows.Next() {
		var f models.FileMetadata
		var mtimeSec, atimeSec, scannedSec int64
		var hash, dupGroup, parentPath, category string
		var isSysInt int

		if err := fRows.Scan(
			&f.ID,
			&f.Path,
			&f.Size,
			&mtimeSec,
			&atimeSec,
			&f.Inode,
			&f.Extension,
			&hash,
			&dupGroup,
			&parentPath,
			&f.StalenessScore,
			&isSysInt,
			&category,
			&scannedSec,
		); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("failed to scan duplicate file row: %w", err)
		}

		f.Mtime = time.Unix(mtimeSec, 0)
		f.Atime = time.Unix(atimeSec, 0)
		f.LastScannedAt = time.Unix(scannedSec, 0)
		f.ContentHash = hash
		f.DuplicateGroupID = dupGroup
		f.ParentPath = parentPath
		f.IsSystem = isSysInt == 1
		f.Category = models.FileCategory(category)

		if g, exists := groupMap[dupGroup]; exists {
			g.Files = append(g.Files, f)
		}
	}

	// Reconstruct ordered slice matching groupIDs order & tag hardlink twins
	groups = make([]models.DuplicateGroup, 0, len(groupIDs))
	for _, id := range groupIDs {
		if g, ok := groupMap[id]; ok {
			seenInodes := make(map[uint64]bool)
			hardlinkCount := 0

			for i := range g.Files {
				file := &g.Files[i]
				if file.Inode > 0 {
					if seenInodes[file.Inode] {
						file.IsHardlink = true
						hardlinkCount++
					} else {
						seenInodes[file.Inode] = true
					}
				}
			}

			g.HardlinkCount = hardlinkCount
			g.HasHardlinks = hardlinkCount > 0
			groups = append(groups, *g)
		}
	}

	return groups, totalGroups, totalDupFiles, totalWastedBytes, nil
}

// GetDuplicateGroups queries SQLite for all duplicate clusters without N+1 query loop.
func (d *DB) GetDuplicateGroups(ctx context.Context) ([]models.DuplicateGroup, error) {
	groups, _, _, _, err := d.GetDuplicateGroupsPaginated(ctx, 1, 100000)
	return groups, err
}

// GetDuplicateBreakdown computes extension & directory name breakdowns for duplicates.
func (d *DB) GetDuplicateBreakdown(ctx context.Context) (*models.DuplicateBreakdownResponse, error) {
	if cached, ok := d.getCachedDupBreakdown(); ok {
		return cached, nil
	}
	gen := d.cache.gen.Load()

	d.mu.RLock()
	defer d.mu.RUnlock()

	resp := &models.DuplicateBreakdownResponse{
		Extensions:  []models.ExtensionBreakdownItem{},
		Directories: []models.DirBreakdownItem{},
	}

	// 1. Extension Breakdown for duplicate files (uses materialized duplicate_groups to avoid COUNT(DISTINCT)!)
	extQuery := `
	SELECT
		CASE WHEN f.extension = '' THEN 'no extension' ELSE LOWER(f.extension) END AS ext,
		SUM(g.copy_count) AS cnt,
		SUM(g.wasted_bytes) AS wasted_size
	FROM duplicate_groups g
	JOIN (
		SELECT duplicate_group_id, size, MIN(extension) AS extension
		FROM files
		WHERE duplicate_group_id IS NOT NULL AND duplicate_group_id != ''
		GROUP BY duplicate_group_id, size
	) f ON f.duplicate_group_id = g.content_hash AND f.size = g.file_size
	WHERE g.wasted_bytes > 0
	GROUP BY ext
	ORDER BY wasted_size DESC
	LIMIT 10;
	`
	rows, err := d.Conn.QueryContext(ctx, extQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to query duplicate extension breakdown: %w", err)
	}
	var grandTotal int64
	extItems := []models.ExtensionBreakdownItem{}
	for rows.Next() {
		var ext string
		var count, totalSize int64
		if err := rows.Scan(&ext, &count, &totalSize); err == nil {
			extItems = append(extItems, models.ExtensionBreakdownItem{
				Extension:  ext,
				Count:      count,
				TotalBytes: totalSize,
			})
			grandTotal += totalSize
		}
	}
	rows.Close()

	if grandTotal > 0 {
		for i := range extItems {
			extItems[i].Percentage = (float64(extItems[i].TotalBytes) / float64(grandTotal)) * 100.0
		}
	}
	resp.Extensions = extItems
	resp.TotalWastedBytes = grandTotal

	// 2. Directory & Parent Path Breakdown for duplicate clusters (normalized dirs JOIN)
	dirQuery := `
	SELECT 
		d.path,
		COUNT(*) as cnt,
		COALESCE(SUM(f.size), 0) as total_size
	FROM files f
	JOIN dirs d ON f.dir_id = d.id
	WHERE f.duplicate_group_id IS NOT NULL AND f.duplicate_group_id != ''
	GROUP BY f.dir_id
	ORDER BY total_size DESC
	LIMIT 10;
	`
	dRows, err := d.Conn.QueryContext(ctx, dirQuery)
	if err == nil {
		var dirTotal int64
		dirItems := []models.DirBreakdownItem{}
		for dRows.Next() {
			var pPath string
			var count, totalSize int64
			if err := dRows.Scan(&pPath, &count, &totalSize); err == nil {
				dirName := filepath.Base(pPath)
				if dirName == "." || dirName == "/" || dirName == "" {
					dirName = pPath
				}
				dirItems = append(dirItems, models.DirBreakdownItem{
					DirName:    dirName,
					Count:      count,
					TotalBytes: totalSize,
				})
				dirTotal += totalSize
			}
		}
		dRows.Close()

		if dirTotal > 0 {
			for i := range dirItems {
				dirItems[i].Percentage = (float64(dirItems[i].TotalBytes) / float64(dirTotal)) * 100.0
			}
		}
		resp.Directories = dirItems
	}

	d.setCachedDupBreakdown(gen, resp)
	return resp, nil
}

// GetStaleBreakdown computes file extension breakdown for stale files (staleness_score >= 0.01).
func (d *DB) GetStaleBreakdown(ctx context.Context) (*models.StaleBreakdownResponse, error) {
	if cached, ok := d.getCachedStaleBreakdown(); ok {
		return cached, nil
	}
	gen := d.cache.gen.Load()

	d.mu.RLock()
	defer d.mu.RUnlock()

	resp := &models.StaleBreakdownResponse{
		Extensions: []models.ExtensionBreakdownItem{},
	}

	extQuery := `
	SELECT 
		CASE WHEN extension = '' THEN 'no extension' ELSE LOWER(extension) END as ext,
		COUNT(*) as cnt,
		COALESCE(SUM(size), 0) as total_size
	FROM files
	WHERE staleness_score >= 0.01
	GROUP BY ext
	ORDER BY total_size DESC
	LIMIT 10;
	`
	rows, err := d.Conn.QueryContext(ctx, extQuery)
	if err != nil {
		return resp, nil
	}
	defer rows.Close()

	var grandTotal int64
	extItems := []models.ExtensionBreakdownItem{}
	for rows.Next() {
		var ext string
		var count, totalSize int64
		if err := rows.Scan(&ext, &count, &totalSize); err == nil {
			extItems = append(extItems, models.ExtensionBreakdownItem{
				Extension:  ext,
				Count:      count,
				TotalBytes: totalSize,
			})
			grandTotal += totalSize
		}
	}

	if grandTotal > 0 {
		for i := range extItems {
			extItems[i].Percentage = (float64(extItems[i].TotalBytes) / float64(grandTotal)) * 100.0
		}
	}
	resp.Extensions = extItems
	resp.TotalStaleBytes = grandTotal

	d.setCachedStaleBreakdown(gen, resp)
	return resp, nil
}


// BrowseDirectory lists direct child files and aggregated subdirectories of a directory (Fix 6).
func (d *DB) BrowseDirectory(ctx context.Context, dirPath string) (*models.DirectoryBrowseResponse, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	cleanDir := filepath.Clean(dirPath)
	parentDir := filepath.Dir(cleanDir)
	if cleanDir == parentDir {
		parentDir = ""
	}

	resp := &models.DirectoryBrowseResponse{
		CurrentPath: cleanDir,
		ParentPath:  parentDir,
		Items:       []models.DirectoryBrowseItem{},
	}

	// 1. Query direct child files via normalized dirs(id, path) FK lookup
	filesQuery := `
	SELECT f.id, f.path, f.size, f.mtime, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category
	FROM files f
	JOIN dirs d ON f.dir_id = d.id
	WHERE d.path = ?
	ORDER BY f.size DESC;
	`
	fRows, err := d.Conn.QueryContext(ctx, filesQuery, cleanDir)
	if err != nil {
		return nil, fmt.Errorf("failed to browse files in %q: %w", cleanDir, err)
	}
	defer fRows.Close()

	for fRows.Next() {
		var id int64
		var path, hash, dupGroup, category string
		var size, mtimeSec int64
		var score float64
		var isSysInt int

		if err := fRows.Scan(&id, &path, &size, &mtimeSec, &hash, &dupGroup, &score, &isSysInt, &category); err != nil {
			return nil, fmt.Errorf("failed to scan browse file: %w", err)
		}

		resp.Items = append(resp.Items, models.DirectoryBrowseItem{
			Path:           path,
			Name:           filepath.Base(path),
			IsDir:          false,
			IsScanned:      true,
			Size:           size,
			Mtime:          time.Unix(mtimeSec, 0),
			Category:       models.FileCategory(category),
			IsSystem:       isSysInt == 1,
			StalenessScore: score,
			IsDuplicate:    dupGroup != "",
		})
		resp.TotalBytes += size
	}
	fRows.Close()

	// 2. Query direct subdirectories using B-tree range scan on dirs.path (replaces slow LIKE full scan!)
	prefix := cleanDir
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	// ASCII '/' is 0x2F, '0' is 0x30 — range [prefix, prefix_before_slash+'0') matches all children cleanly.
	upperBound := strings.TrimSuffix(prefix, "/") + "0"

	dirsQuery := `
	SELECT d.path, COUNT(*), COALESCE(SUM(f.size), 0), MAX(f.mtime)
	FROM dirs d
	JOIN files f ON f.dir_id = d.id
	WHERE d.path >= ? AND d.path < ?
	GROUP BY d.id;
	`
	dRows, err := d.Conn.QueryContext(ctx, dirsQuery, prefix, upperBound)
	if err != nil {
		return nil, fmt.Errorf("failed to browse subdirectories in %q: %w", cleanDir, err)
	}
	defer dRows.Close()

	type SubDirAgg struct {
		Name      string
		FullPath  string
		Size      int64
		ItemCount int64
		MaxMtime  int64
	}
	subDirMap := make(map[string]*SubDirAgg)

	for dRows.Next() {
		var subParent string
		var count, bytes, maxMtime int64
		if err := dRows.Scan(&subParent, &count, &bytes, &maxMtime); err != nil {
			return nil, fmt.Errorf("failed to scan sub dir aggregation: %w", err)
		}

		rel := strings.TrimPrefix(subParent, prefix)
		parts := strings.Split(rel, "/")
		if len(parts) > 0 && parts[0] != "" {
			dirName := parts[0]
			fullSubPath := filepath.Join(cleanDir, dirName)
			if agg, exists := subDirMap[dirName]; exists {
				agg.Size += bytes
				agg.ItemCount += count
				if maxMtime > agg.MaxMtime {
					agg.MaxMtime = maxMtime
				}
			} else {
				subDirMap[dirName] = &SubDirAgg{
					Name:      dirName,
					FullPath:  fullSubPath,
					Size:      bytes,
					ItemCount: count,
					MaxMtime:  maxMtime,
				}
			}
		}
	}
	dRows.Close()

	var dirItems []models.DirectoryBrowseItem
	for _, agg := range subDirMap {
		dirItems = append(dirItems, models.DirectoryBrowseItem{
			Path:      agg.FullPath,
			Name:      agg.Name,
			IsDir:     true,
			IsScanned: true,
			Size:      agg.Size,
			ItemCount: agg.ItemCount,
			Mtime:     time.Unix(agg.MaxMtime, 0),
		})
		resp.TotalBytes += agg.Size
	}

	// 3. Lazy Physical Directory Read: Read physical subdirectories from OS disk
	// To support full physical hierarchy browsing with faded unscanned folders.
	if entries, err := os.ReadDir(cleanDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				dirName := entry.Name()
				if _, exists := subDirMap[dirName]; !exists {
					fullSubPath := filepath.Join(cleanDir, dirName)
					modTime := time.Now()
					if info, err := entry.Info(); err == nil {
						modTime = info.ModTime()
					}
					dirItems = append(dirItems, models.DirectoryBrowseItem{
						Path:      fullSubPath,
						Name:      dirName,
						IsDir:     true,
						IsScanned: false, // Unscanned physical folder
						Size:      0,
						ItemCount: 0,
						Mtime:     modTime,
					})
				}
			}
		}
	}

	resp.Items = append(dirItems, resp.Items...)
	resp.TotalItems = len(resp.Items)

	return resp, nil
}

// RecordSnapshot writes a point-in-time summary to scan_snapshots.
func (d *DB) RecordSnapshot(ctx context.Context, rootPath string, totalFiles int64, totalBytes int64) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	query := `
	INSERT INTO scan_snapshots (scanned_at, root_path, total_files, total_bytes)
	VALUES (?, ?, ?, ?);
	`
	now := time.Now().Unix()
	res, err := d.Conn.ExecContext(ctx, query, now, rootPath, totalFiles, totalBytes)
	if err != nil {
		return 0, fmt.Errorf("failed to record scan snapshot: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	d.invalidateCache()
	return id, nil
}

// GetSnapshots retrieves the most recent scan snapshots ordered chronologically (oldest -> newest).
func (d *DB) GetSnapshots(ctx context.Context, limit int) ([]models.ScanSnapshot, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if limit <= 0 {
		limit = 50
	}

	query := `
	SELECT id, scanned_at, root_path, total_files, total_bytes
	FROM (
		SELECT id, scanned_at, root_path, total_files, total_bytes
		FROM scan_snapshots
		ORDER BY scanned_at DESC, id DESC
		LIMIT ?
	)
	ORDER BY scanned_at ASC, id ASC;
	`

	rows, err := d.Conn.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query snapshots: %w", err)
	}
	defer rows.Close()

	var snapshots []models.ScanSnapshot
	for rows.Next() {
		var s models.ScanSnapshot
		var scannedSec int64
		if err := rows.Scan(&s.ID, &scannedSec, &s.RootPath, &s.TotalFiles, &s.TotalBytes); err != nil {
			return nil, fmt.Errorf("failed to scan snapshot row: %w", err)
		}
		s.ScannedAt = time.Unix(scannedSec, 0)
		snapshots = append(snapshots, s)
	}

	return snapshots, rows.Err()
}

// GetSnapshotsByRoot retrieves the most recent snapshots for a specific root directory in chronological order.
func (d *DB) GetSnapshotsByRoot(ctx context.Context, rootPath string, limit int) ([]models.ScanSnapshot, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if limit <= 0 {
		limit = 50
	}
	cleanRoot := filepath.Clean(rootPath)
	likePrefix := escapeLike(cleanRoot) + "/%"

	query := `
	SELECT id, scanned_at, root_path, total_files, total_bytes
	FROM (
		SELECT id, scanned_at, root_path, total_files, total_bytes
		FROM scan_snapshots
		WHERE root_path = ? OR root_path LIKE ? ESCAPE '\'
		ORDER BY scanned_at DESC, id DESC
		LIMIT ?
	)
	ORDER BY scanned_at ASC, id ASC;
	`

	rows, err := d.Conn.QueryContext(ctx, query, cleanRoot, likePrefix, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query snapshots by root: %w", err)
	}
	defer rows.Close()

	var snapshots []models.ScanSnapshot
	for rows.Next() {
		var s models.ScanSnapshot
		var scannedSec int64
		if err := rows.Scan(&s.ID, &scannedSec, &s.RootPath, &s.TotalFiles, &s.TotalBytes); err != nil {
			return nil, fmt.Errorf("failed to scan snapshot row: %w", err)
		}
		s.ScannedAt = time.Unix(scannedSec, 0)
		snapshots = append(snapshots, s)
	}

	return snapshots, rows.Err()
}

// GetScannedRoots returns distinct root directories recorded in scan_snapshots.
func (d *DB) GetScannedRoots(ctx context.Context) ([]string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	rows, err := d.Conn.QueryContext(ctx, `SELECT DISTINCT root_path FROM scan_snapshots ORDER BY root_path ASC`)
	if err != nil {
		return nil, fmt.Errorf("failed to query scanned roots: %w", err)
	}
	defer rows.Close()

	var roots []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		roots = append(roots, r)
	}
	return roots, rows.Err()
}

// GetTotalStats returns aggregated metrics from the files table.
func (d *DB) GetTotalStats(ctx context.Context) (totalFiles int64, totalBytes int64, err error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	row := d.Conn.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(size), 0) FROM files")
	err = row.Scan(&totalFiles, &totalBytes)
	return
}

// GetCategoryBreakdown returns file counts and storage size grouped by category.
func (d *DB) GetCategoryBreakdown(ctx context.Context) ([]models.CategoryBreakdown, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.getCategoryBreakdownLocked(ctx)
}

func (d *DB) getCategoryBreakdownLocked(ctx context.Context) ([]models.CategoryBreakdown, error) {
	query := `
	SELECT COALESCE(category, 'user'), COUNT(*), COALESCE(SUM(size), 0)
	FROM files
	GROUP BY category
	ORDER BY SUM(size) DESC;
	`
	rows, err := d.Conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query category breakdown: %w", err)
	}
	defer rows.Close()

	var list []models.CategoryBreakdown
	for rows.Next() {
		var cat string
		var count, bytes int64
		if err := rows.Scan(&cat, &count, &bytes); err != nil {
			return nil, fmt.Errorf("failed to scan category breakdown row: %w", err)
		}
		list = append(list, models.CategoryBreakdown{
			Category:   models.FileCategory(cat),
			TotalFiles: count,
			TotalBytes: bytes,
		})
	}
	return list, rows.Err()
}

// GetStorageStats returns a high-level summary of the indexed storage state for dashboards.
func (d *DB) GetStorageStats(ctx context.Context) (*models.StorageStats, error) {
	if cached, ok := d.getCachedStats(); ok {
		return cached, nil
	}
	gen := d.cache.gen.Load()

	d.mu.RLock()
	defer d.mu.RUnlock()

	stats := &models.StorageStats{}

	// Total files and bytes
	row := d.Conn.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(size), 0) FROM files")
	if err := row.Scan(&stats.TotalFiles, &stats.TotalBytes); err != nil {
		return nil, fmt.Errorf("failed to query file totals: %w", err)
	}

	// Fast read from materialized duplicate_groups summary table.
	dupRow := d.Conn.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(wasted_bytes), 0), COALESCE(SUM(copy_count), 0)
		FROM duplicate_groups;
	`)
	if err := dupRow.Scan(&stats.TotalDuplicates, &stats.TotalWastedBytes, &stats.TotalDuplicateFiles); err != nil {
		return nil, fmt.Errorf("failed to query duplicate stats: %w", err)
	}

	// Total inactive stale files (30+ days threshold, aligned with default min_score=0.05)
	cutoff30 := time.Now().AddDate(0, 0, -30).Unix()
	staleRow := d.Conn.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(size), 0)
		FROM files
		WHERE mtime <= ? AND staleness_score >= 0.05;
	`, cutoff30)
	if err := staleRow.Scan(&stats.TotalStaleFiles, &stats.TotalStaleBytes); err != nil {
		return nil, fmt.Errorf("failed to query stale stats: %w", err)
	}

	// Total snapshots
	snapRow := d.Conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM scan_snapshots")
	if err := snapRow.Scan(&stats.TotalSnapshots); err != nil {
		return nil, fmt.Errorf("failed to query snapshot count: %w", err)
	}

	// Call locked helper to avoid recursive RLock() deadlock.
	catList, err := d.getCategoryBreakdownLocked(ctx)
	if err != nil {
		return nil, err
	}
	stats.Categories = catList

	d.setCachedStats(gen, stats)
	return stats, nil
}

// GetFilesByIDs retrieves metadata for specific file IDs.
func (d *DB) GetFilesByIDs(ctx context.Context, ids []int64) ([]models.FileMetadata, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	var results []models.FileMetadata
	for _, id := range ids {
		f, err := d.getFileByIDLocked(ctx, id)
		if err == nil && f != nil {
			results = append(results, *f)
		}
	}
	return results, nil
}

// GetFileByID retrieves a single file record by ID.
func (d *DB) GetFileByID(ctx context.Context, id int64) (*models.FileMetadata, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.getFileByIDLocked(ctx, id)
}

func (d *DB) getFileByIDLocked(ctx context.Context, id int64) (*models.FileMetadata, error) {
	query := `
	SELECT f.id, f.path, f.size, f.mtime, f.atime, f.inode, COALESCE(f.dev, 0), f.extension, COALESCE(f.content_hash, ''), COALESCE(f.duplicate_group_id, ''), COALESCE(d.path, ''), COALESCE(f.staleness_score, 0.0), f.is_system, f.category, f.last_scanned_at
	FROM files f
	LEFT JOIN dirs d ON f.dir_id = d.id
	WHERE f.id = ?;
	`
	row := d.Conn.QueryRowContext(ctx, query, id)

	var f models.FileMetadata
	var mtimeSec, atimeSec, scannedSec int64
	var hash, dupGroup, parentPath, category string
	var isSysInt int

	err := row.Scan(
		&f.ID,
		&f.Path,
		&f.Size,
		&mtimeSec,
		&atimeSec,
		&f.Inode,
		&f.Dev,
		&f.Extension,
		&hash,
		&dupGroup,
		&parentPath,
		&f.StalenessScore,
		&isSysInt,
		&category,
		&scannedSec,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to scan file row %d: %w", id, err)
	}

	f.Mtime = time.Unix(mtimeSec, 0)
	f.Atime = time.Unix(atimeSec, 0)
	f.LastScannedAt = time.Unix(scannedSec, 0)
	f.ContentHash = hash
	f.DuplicateGroupID = dupGroup
	f.ParentPath = parentPath
	f.IsSystem = isSysInt == 1
	f.Category = models.FileCategory(category)

	return &f, nil
}

// DeleteFileByID purges a single file record and incrementally updates its duplicate_groups entry.
func (d *DB) DeleteFileByID(ctx context.Context, id int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var dupHash sql.NullString
	var fileSize int64
	err = tx.QueryRowContext(ctx, "SELECT duplicate_group_id, size FROM files WHERE id = ?", id).Scan(&dupHash, &fileSize)
	if err != nil && err != sql.ErrNoRows {
		return err
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM files WHERE id = ?", id); err != nil {
		return err
	}

	if dupHash.Valid && dupHash.String != "" {
		var copies, uniqInodes int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*), COUNT(DISTINCT CASE WHEN inode > 0 THEN inode ELSE id END)
			FROM files
			WHERE content_hash = ? AND size = ?;
		`, dupHash.String, fileSize).Scan(&copies, &uniqInodes); err != nil {
			return err
		}
		if copies <= 1 {
			_, _ = tx.ExecContext(ctx, "DELETE FROM duplicate_groups WHERE content_hash = ? AND file_size = ?", dupHash.String, fileSize)
			_, _ = tx.ExecContext(ctx, "UPDATE files SET duplicate_group_id = NULL WHERE content_hash = ? AND size = ?", dupHash.String, fileSize)
		} else {
			wasted := int64(0)
			if uniqInodes > 1 {
				wasted = (uniqInodes - 1) * fileSize
			}
			_, _ = tx.ExecContext(ctx, `
				UPDATE duplicate_groups
				SET copy_count = ?, unique_inodes = ?, wasted_bytes = ?
				WHERE content_hash = ? AND file_size = ?;
			`, copies, uniqInodes, wasted, dupHash.String, fileSize)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	d.invalidateCache()
	return nil
}

// LogAction inserts an immutable record into actions_log.
func (d *DB) LogAction(ctx context.Context, filePath string, mode models.ActionMode, trashedToPath *string, fileSize int64) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	query := `
	INSERT INTO actions_log (file_path, action_mode, trashed_to_path, file_size, status, performed_at)
	VALUES (?, ?, ?, ?, 'completed', ?);
	`
	now := time.Now().Unix()
	var tPath sql.NullString
	if trashedToPath != nil {
		tPath.String = *trashedToPath
		tPath.Valid = true
	}

	res, err := d.Conn.ExecContext(ctx, query, filePath, string(mode), tPath, fileSize, now)
	if err != nil {
		return 0, fmt.Errorf("failed to record action log: %w", err)
	}
	return res.LastInsertId()
}

// MarkActionRestored marks a trash audit log entry as restored without deleting audit history.
func (d *DB) MarkActionRestored(ctx context.Context, id int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now().Unix()
	_, err := d.Conn.ExecContext(ctx, `UPDATE actions_log SET status = 'restored', restored_at = ? WHERE id = ?`, now, id)
	return err
}

// GetActionLogByID retrieves a specific action log record.
func (d *DB) GetActionLogByID(ctx context.Context, id int64) (*models.ActionLog, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	query := `
	SELECT id, file_path, action_mode, trashed_to_path, file_size, COALESCE(status, 'completed'), performed_at, restored_at
	FROM actions_log
	WHERE id = ?;
	`
	row := d.Conn.QueryRowContext(ctx, query, id)

	var l models.ActionLog
	var trashedPath sql.NullString
	var restoredSec sql.NullInt64
	var perfSec int64
	var mode string

	if err := row.Scan(&l.ID, &l.FilePath, &mode, &trashedPath, &l.FileSize, &l.Status, &perfSec, &restoredSec); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to scan action log row: %w", err)
	}
	l.ActionMode = models.ActionMode(mode)
	if trashedPath.Valid {
		l.TrashedToPath = &trashedPath.String
	}
	l.PerformedAt = time.Unix(perfSec, 0)
	if restoredSec.Valid {
		rt := time.Unix(restoredSec.Int64, 0)
		l.RestoredAt = &rt
	}
	return &l, nil
}

// DeleteActionLog is retained for compatibility; Restore now uses MarkActionRestored to preserve audit immutability.
func (d *DB) DeleteActionLog(ctx context.Context, id int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	_, err := d.Conn.ExecContext(ctx, "DELETE FROM actions_log WHERE id = ?", id)
	return err
}

// GetActionLogs queries the immutable audit log of cleanup actions.
func (d *DB) GetActionLogs(ctx context.Context, limit int) ([]models.ActionLog, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if limit <= 0 {
		limit = 50
	}

	query := `
	SELECT id, file_path, action_mode, trashed_to_path, file_size, COALESCE(status, 'completed'), performed_at, restored_at
	FROM actions_log
	ORDER BY performed_at DESC, id DESC
	LIMIT ?;
	`
	rows, err := d.Conn.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query action logs: %w", err)
	}
	defer rows.Close()

	var logs []models.ActionLog
	for rows.Next() {
		var l models.ActionLog
		var trashedPath sql.NullString
		var restoredSec sql.NullInt64
		var perfSec int64
		var mode string

		if err := rows.Scan(&l.ID, &l.FilePath, &mode, &trashedPath, &l.FileSize, &l.Status, &perfSec, &restoredSec); err != nil {
			return nil, fmt.Errorf("failed to scan action log row: %w", err)
		}
		l.ActionMode = models.ActionMode(mode)
		if trashedPath.Valid {
			l.TrashedToPath = &trashedPath.String
		}
		l.PerformedAt = time.Unix(perfSec, 0)
		if restoredSec.Valid {
			rt := time.Unix(restoredSec.Int64, 0)
			l.RestoredAt = &rt
		}
		logs = append(logs, l)
	}
	return logs, rows.Err()
}
