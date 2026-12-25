package db

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"dentry/go-core/internal/models"
)

// summaryCache caches expensive aggregate read models (stats, duplicate breakdown, stale breakdown)
// using an atomic generation counter ("dirty flag").
//
// Invariants:
//   - Every DB write bumps gen via invalidateCache().
//   - Reads return a cached copy ONLY when entryGen == current gen (zero stale reads).
//   - Recomputations capture gen before querying and refuse to commit to cache if gen changed
//     mid-query (prevents a slow concurrent read from restoring outdated numbers after a delete).
//   - StartCacheWarmer() coalesces bursts of invalidations into a single background rebuild.
type summaryCache struct {
	gen atomic.Uint64

	mu                sync.RWMutex
	stats             *models.StorageStats
	statsGen          uint64
	dupBreakdown      *models.DuplicateBreakdownResponse
	dupBreakdownGen   uint64
	staleBreakdown    *models.StaleBreakdownResponse
	staleBreakdownGen uint64

	warmCh chan struct{}
}

func (c *summaryCache) init() {
	c.gen.Store(1)
	c.warmCh = make(chan struct{}, 1)
}

// CacheGeneration returns the current data generation counter (useful for diagnostics & tests).
func (d *DB) CacheGeneration() uint64 {
	return d.cache.gen.Load()
}

func (d *DB) invalidateCache() {
	d.cache.gen.Add(1)
	if d.cache.warmCh != nil {
		select {
		case d.cache.warmCh <- struct{}{}:
		default:
		}
	}
}

func (d *DB) getCachedStats() (*models.StorageStats, bool) {
	cur := d.cache.gen.Load()
	d.cache.mu.RLock()
	defer d.cache.mu.RUnlock()
	if d.cache.stats == nil || d.cache.statsGen != cur {
		return nil, false
	}
	cp := *d.cache.stats
	if d.cache.stats.Categories != nil {
		cp.Categories = make([]models.CategoryBreakdown, len(d.cache.stats.Categories))
		copy(cp.Categories, d.cache.stats.Categories)
	}
	return &cp, true
}

func (d *DB) setCachedStats(gen uint64, s *models.StorageStats) {
	if s == nil || d.cache.gen.Load() != gen {
		return
	}
	cp := *s
	if s.Categories != nil {
		cp.Categories = make([]models.CategoryBreakdown, len(s.Categories))
		copy(cp.Categories, s.Categories)
	}
	d.cache.mu.Lock()
	if d.cache.gen.Load() == gen {
		d.cache.stats = &cp
		d.cache.statsGen = gen
	}
	d.cache.mu.Unlock()
}

func (d *DB) getCachedDupBreakdown() (*models.DuplicateBreakdownResponse, bool) {
	cur := d.cache.gen.Load()
	d.cache.mu.RLock()
	defer d.cache.mu.RUnlock()
	if d.cache.dupBreakdown == nil || d.cache.dupBreakdownGen != cur {
		return nil, false
	}
	cp := *d.cache.dupBreakdown
	cp.Extensions = append([]models.ExtensionBreakdownItem(nil), d.cache.dupBreakdown.Extensions...)
	cp.Directories = append([]models.DirBreakdownItem(nil), d.cache.dupBreakdown.Directories...)
	return &cp, true
}

func (d *DB) setCachedDupBreakdown(gen uint64, r *models.DuplicateBreakdownResponse) {
	if r == nil || d.cache.gen.Load() != gen {
		return
	}
	cp := *r
	cp.Extensions = append([]models.ExtensionBreakdownItem(nil), r.Extensions...)
	cp.Directories = append([]models.DirBreakdownItem(nil), r.Directories...)
	d.cache.mu.Lock()
	if d.cache.gen.Load() == gen {
		d.cache.dupBreakdown = &cp
		d.cache.dupBreakdownGen = gen
	}
	d.cache.mu.Unlock()
}

func (d *DB) getCachedStaleBreakdown() (*models.StaleBreakdownResponse, bool) {
	cur := d.cache.gen.Load()
	d.cache.mu.RLock()
	defer d.cache.mu.RUnlock()
	if d.cache.staleBreakdown == nil || d.cache.staleBreakdownGen != cur {
		return nil, false
	}
	cp := *d.cache.staleBreakdown
	cp.Extensions = append([]models.ExtensionBreakdownItem(nil), d.cache.staleBreakdown.Extensions...)
	return &cp, true
}

func (d *DB) setCachedStaleBreakdown(gen uint64, r *models.StaleBreakdownResponse) {
	if r == nil || d.cache.gen.Load() != gen {
		return
	}
	cp := *r
	cp.Extensions = append([]models.ExtensionBreakdownItem(nil), r.Extensions...)
	d.cache.mu.Lock()
	if d.cache.gen.Load() == gen {
		d.cache.staleBreakdown = &cp
		d.cache.staleBreakdownGen = gen
	}
	d.cache.mu.Unlock()
}

// WarmSummaryCache populates any stale summary cache entries.
func (d *DB) WarmSummaryCache(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	_, _ = d.GetStorageStats(ctx)
	if ctx.Err() != nil {
		return
	}
	_, _ = d.GetDuplicateBreakdown(ctx)
	if ctx.Err() != nil {
		return
	}
	_, _ = d.GetStaleBreakdown(ctx)
}

// StartCacheWarmer listens for invalidations and debounces background cache rebuilds
// (coalescing rapid bursts like batch deletes or scan writes into one refresh).
// Exits cleanly when ctx is canceled.
func (d *DB) StartCacheWarmer(ctx context.Context) {
	const debounce = 150 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.cache.warmCh:
			timer := time.NewTimer(debounce)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				// Drain any redundant signal that arrived during debounce.
				select {
				case <-d.cache.warmCh:
				default:
				}
				d.WarmSummaryCache(ctx)
			}
		}
	}
}
