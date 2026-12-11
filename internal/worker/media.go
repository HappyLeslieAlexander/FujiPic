package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"fujipic/internal/id"
	"fujipic/internal/imagefile"
	"fujipic/internal/media"
	"fujipic/internal/store"
)

type PreviewConverter interface {
	Convert(context.Context, string, string, string, int64, int) (*imagefile.Info, error)
}

type Media struct {
	Store               *store.Store
	Buckets             BucketResolver
	Client              PreviewConverter
	Interval            time.Duration
	TempDir             string
	MaxBytes, MaxPixels int64
	MaxDim              int
	Log                 *slog.Logger
}

func (m *Media) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Media) Run(ctx context.Context) {
	interval := m.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for ctx.Err() == nil && m.runOnceSafe(ctx) {
			}
		}
	}
}

func (m *Media) runOnceSafe(ctx context.Context) bool {
	defer func() {
		if r := recover(); r != nil {
			m.log().Error("media worker panic", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	return m.RunOnce(ctx)
}

func (m *Media) RunOnce(ctx context.Context) bool {
	j, err := m.Store.ClaimMedia(ctx)
	if errors.Is(err, store.ErrNotFound) {
		// Limit historical work to one item per idle tick.
		m.backfillOne(ctx)
		return false
	}
	if err != nil {
		m.log().Error("claim preview", "err", err)
		return false
	}
	jobCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	err = m.process(jobCtx, *j)
	cancel()
	if err != nil {
		m.log().Warn("preview failed", "image", j.ImageID, "attempt", j.Attempts, "err", err)
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		if errors.Is(err, media.ErrBusy) {
			if e := m.Store.DeferPreview(cleanup, *j); e != nil && !errors.Is(e, store.ErrConflict) {
				m.log().Error("defer busy preview", "err", e)
			}
			return false
		}
		permanent := errors.Is(err, imagefile.ErrUnsupported) || errors.Is(err, imagefile.ErrDimensions) || errors.Is(err, imagefile.ErrTooLarge)
		reason := "temporary"
		switch {
		case permanent:
			reason = "unsupported"
		case errors.Is(err, store.ErrQuotaExceeded):
			reason = "quota"
		case errors.Is(err, store.ErrBucketCapacity):
			reason = "capacity"
		}
		if e := m.Store.FailPreviewWithReason(cleanup, *j, reason, permanent); e != nil && !errors.Is(e, store.ErrConflict) {
			m.log().Error("record preview failure", "err", e)
		}
		return false
	}
	return true
}

func (m *Media) process(ctx context.Context, j store.MediaJob) error {
	img, err := m.Store.AdminImageByID(ctx, j.ImageID)
	if err != nil {
		return err
	}
	if img.DeletedAt != nil {
		return store.ErrNotFound
	}
	objects, err := m.Buckets.Resolve(ctx, img.BucketID)
	if err != nil {
		return err
	}
	obj, err := objects.Get(ctx, img.ObjectKey, "")
	if err != nil {
		return err
	}
	defer obj.Body.Close()
	if m.MaxBytes < 0 {
		return imagefile.ErrTooLarge
	}
	if m.TempDir != "" {
		if err := os.MkdirAll(m.TempDir, 0o750); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(m.TempDir, "fujipic-upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	limit := m.MaxBytes
	if img.SizeBytes >= 0 && img.SizeBytes < limit {
		limit = img.SizeBytes
	}
	if limit < math.MaxInt64 {
		limit++
	}
	n, err := io.Copy(f, io.LimitReader(obj.Body, limit))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n > img.SizeBytes || n > m.MaxBytes {
		return imagefile.ErrTooLarge
	}
	if n < img.SizeBytes {
		return fmt.Errorf("short read from storage: got %d of %d bytes: %w", n, img.SizeBytes, io.ErrUnexpectedEOF)
	}
	info, err := m.Client.Convert(ctx, f.Name(), imagefile.ExtendedFormat(img.ObjectKey), m.TempDir, m.MaxPixels, m.MaxDim)
	if err != nil {
		return err
	}
	defer info.Cleanup()
	key := strings.TrimSuffix(img.ObjectKey, "."+imagefile.ExtendedFormat(img.ObjectKey)) + "-" + id.Random(16) + ".preview.png"
	thumb, err := galleryThumbnail(info)
	if err != nil {
		return err
	}
	thumbKey := ""
	if len(thumb) > 0 {
		thumbKey = strings.TrimSuffix(key, ".preview.png") + ".thumb.png"
	}
	err = m.Store.ReservePreviewPair(ctx, j, key, info.Size, thumbKey, int64(len(thumb)))
	if len(thumb) > 0 && (errors.Is(err, store.ErrQuotaExceeded) || errors.Is(err, store.ErrBucketCapacity)) {
		// A gallery optimization must not strand an otherwise publishable preview.
		thumbKey = ""
		err = m.Store.ReservePreview(ctx, j, key, info.Size)
	}
	if err != nil {
		return err
	}
	output, err := os.Open(info.TempPath)
	if err != nil {
		return err
	}
	defer output.Close()
	err = objects.Put(ctx, key, output, info.Size, "image/png")
	if err == nil && thumbKey != "" {
		err = objects.Put(ctx, thumbKey, bytes.NewReader(thumb), int64(len(thumb)), "image/png")
	}
	if err == nil {
		err = m.Store.CompletePreview(ctx, j)
	}
	if err != nil {
		// Deletion may have already consumed its cleanup task while PUT was in
		// flight. Re-enqueue after PUT returns, even when the job was removed.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for _, orphan := range []string{key, thumbKey} {
			if orphan == "" {
				continue
			}
			if e := m.Store.AddPendingDelete(cleanup, orphan, img.BucketID); e != nil {
				m.log().Error("queue abandoned preview", "key", orphan, "err", e)
			}
		}
	}
	return err
}
