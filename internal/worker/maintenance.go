// Package worker runs background maintenance: bucket deletion retries and
// CDN cache purges.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"fujipic/internal/cdn"
	"fujipic/internal/model"
	"fujipic/internal/storage"
	"fujipic/internal/store"
)

type BucketResolver interface {
	Default() storage.Store
	Resolve(ctx context.Context, bucketID string) (storage.Store, error)
}

type Maintenance struct {
	Store       *store.Store
	Buckets     BucketResolver
	Purger      cdn.Purger
	Interval    time.Duration
	TempDir     string
	Log         *slog.Logger
	ItemTimeout time.Duration
}

func (m *Maintenance) itemContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := m.ItemTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

func (m *Maintenance) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Maintenance) Run(ctx context.Context) {
	interval := m.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	var wg sync.WaitGroup
	for _, task := range []func(context.Context){m.retryDeletes, m.purgeCDN, func(ctx context.Context) { m.cleanupTemp(ctx); m.cleanupExpired(ctx) }} {
		wg.Add(1)
		go func(task func(context.Context)) {
			defer wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					m.runTask(ctx, task)
				}
			}
		}(task)
	}
	wg.Wait()
}

func (m *Maintenance) runTask(ctx context.Context, task func(context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			m.log().Error("maintenance worker panic", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	task(ctx)
}

func (m *Maintenance) runOnce(ctx context.Context) {
	m.retryDeletes(ctx)
	m.purgeCDN(ctx)
	m.cleanupTemp(ctx)
	m.cleanupExpired(ctx)
}

func (m *Maintenance) cleanupTemp(ctx context.Context) {
	if m.TempDir == "" {
		return
	}
	entries, err := os.ReadDir(m.TempDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.log().Error("list temp upload dir", "err", err)
		}
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "fujipic-upload-") {
			continue
		}
		path := filepath.Join(m.TempDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err == nil {
				m.log().Info("removed stale temp file", "path", path)
			}
		}
	}
}

func (m *Maintenance) cleanupExpired(ctx context.Context) {
	if err := m.Store.PruneHistory(ctx); err != nil {
		m.log().Error("prune retained history", "err", err)
	}
	if sessions, err := m.Store.DeleteExpiredSessions(ctx); err != nil {
		m.log().Error("delete expired sessions", "err", err)
	} else if sessions > 0 {
		m.log().Info("deleted expired sessions", "count", sessions)
	}
	if tokens, err := m.Store.DeleteExpiredTokens(ctx); err != nil {
		m.log().Error("delete expired tokens", "err", err)
	} else if tokens > 0 {
		m.log().Info("deleted expired tokens", "count", tokens)
	}
}

func (m *Maintenance) retryDeletes(ctx context.Context) {
	pending, err := m.Store.PendingDeletes(ctx, 20)
	if err != nil {
		m.log().Error("load pending deletes", "err", err)
		return
	}
	if len(pending) == 0 {
		return
	}
	if m.Buckets == nil {
		m.log().Error("pending deletes need a bucket resolver")
		return
	}
	for _, item := range pending {
		if ctx.Err() != nil {
			return
		}
		itemCtx, cancel := m.itemContext(ctx)
		objects := m.Buckets.Default()
		if item.BucketID != "" {
			objects, err = m.Buckets.Resolve(itemCtx, item.BucketID)
			if err != nil {
				cancel()
				m.log().Warn("pending delete bucket resolve failed", "key", item.ObjectKey, "bucket", item.BucketID, "err", err)
				if markErr := m.Store.MarkPendingDeleteFailure(ctx, item.ObjectKey, item.BucketID, err.Error()); markErr != nil {
					m.log().Error("record pending delete failure", "key", item.ObjectKey, "err", markErr)
				}
				continue
			}
		}
		deleteErr := objects.Delete(itemCtx, item.ObjectKey)
		cancel()
		if err := deleteErr; err != nil {
			m.log().Warn("pending delete retry failed", "key", item.ObjectKey, "err", err)
			if markErr := m.Store.MarkPendingDeleteFailure(ctx, item.ObjectKey, item.BucketID, err.Error()); markErr != nil {
				m.log().Error("record pending delete failure", "key", item.ObjectKey, "err", markErr)
			}
			continue
		}
		if err := m.Store.RemovePendingDelete(ctx, item.ObjectKey, item.BucketID); err != nil {
			m.log().Error("remove pending delete", "key", item.ObjectKey, "err", err)
		}
	}
}

func (m *Maintenance) purgeCDN(ctx context.Context) {
	if m.Purger == nil || !m.Purger.Enabled() {
		return
	}
	pending, err := m.Store.PendingCDNPurges(ctx, 30)
	if err != nil {
		m.log().Error("load cdn purges", "err", err)
		return
	}
	eligible := pending
	if len(eligible) == 0 {
		return
	}
	markFailure := func(p model.CDNPurge, cause error) {
		m.log().Warn("cdn purge failed", "url", p.URL, "attempts", p.Attempts+1, "err", cause)
		if err := m.Store.MarkCDNPurgeFailure(ctx, p.URL, cause.Error()); err != nil {
			m.log().Error("record cdn purge failure", "err", err)
		}
	}

	if batch, ok := m.Purger.(cdn.BatchPurger); ok {
		var purgeSlice func([]model.CDNPurge)
		purgeSlice = func(items []model.CDNPurge) {
			if len(items) == 0 || ctx.Err() != nil {
				return
			}
			urls := make([]string, len(items))
			for i, p := range items {
				urls[i] = p.URL
			}
			itemCtx, cancel := m.itemContext(ctx)
			err := batch.PurgeBatch(itemCtx, urls)
			cancel()
			if err == nil {
				for _, p := range items {
					if err := m.Store.DeleteCDNPurge(ctx, p.URL); err != nil {
						m.log().Error("remove cdn purge", "url", p.URL, "err", err)
					}
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			if len(items) == 1 {
				markFailure(items[0], err)
				return
			}
			mid := len(items) / 2
			purgeSlice(items[:mid])
			purgeSlice(items[mid:])
		}
		purgeSlice(eligible)
		return
	}

	for _, p := range eligible {
		if ctx.Err() != nil {
			return
		}
		itemCtx, cancel := m.itemContext(ctx)
		err := m.Purger.Purge(itemCtx, p.URL)
		cancel()
		if err != nil {
			markFailure(p, err)
			continue
		}
		if err := m.Store.DeleteCDNPurge(ctx, p.URL); err != nil {
			m.log().Error("remove cdn purge", "url", p.URL, "err", err)
		}
	}
}
