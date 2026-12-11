package worker

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fujipic/internal/db"
	"fujipic/internal/imagefile"
	"fujipic/internal/model"
	"fujipic/internal/storage"
	"fujipic/internal/store"
	"fujipic/migrations"
)

type previewConverter struct{}

func TestUpgradeBackfillsPublishedPreviewWithoutChangingLink(t *testing.T) {
	ctx := context.Background()
	s, objects, _, img, closeDB := setupMediaFixture(t, 1<<20, 0, "svg", 3)
	defer closeDB()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 1000, 500))); err != nil {
		t.Fatal(err)
	}
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSuffix(img.ObjectKey, ".svg") + "-abcdefghijklmnopqrstuv.preview.png"
	if err := s.ReservePreview(ctx, *j, key, int64(data.Len())); err != nil {
		t.Fatal(err)
	}
	if err := objects.Put(ctx, key, bytes.NewReader(data.Bytes()), int64(data.Len()), "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := s.CompletePreview(ctx, *j); err != nil {
		t.Fatal(err)
	}
	// Reapply the backfill migration to the populated legacy-ready state.
	if _, err := s.DB().Exec(`DROP TABLE thumbnail_backfill`); err != nil {
		t.Fatal(err)
	}
	script, err := migrations.FS.ReadFile("0013_backfill_gallery_thumbnails.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(string(script)); err != nil {
		t.Fatal(err)
	}
	m := Media{Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}}, TempDir: t.TempDir()}
	m.RunOnce(ctx)
	status, err := s.MediaStatus(ctx, img.ID)
	if err != nil || status.State != "ready" || status.PreviewKey != key || status.ThumbKey == "" || status.PreviewBytes != int64(data.Len()) {
		t.Fatalf("backfilled status: %+v, %v", status, err)
	}
	if _, err := objects.Head(ctx, status.ThumbKey); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimLegacyThumbnail(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("already processed", err)
	}
	if deletes, err := s.PendingDeletes(ctx, 10); err != nil || len(deletes) != 0 {
		t.Fatal("published object queued for removal", deletes, err)
	}
}

func TestGalleryThumbnailFitsCard(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 1000, 500))); err != nil {
		t.Fatal(err)
	}
	info, err := imagefile.Process(&b, t.TempDir(), 1<<20, 500000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer info.Cleanup()
	thumb, err := galleryThumbnail(info)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(thumb))
	if err != nil || cfg.Width != 480 || cfg.Height != 240 {
		t.Fatalf("thumbnail %v: %v", cfg, err)
	}
}

func (previewConverter) Convert(_ context.Context, _, _, tmp string, _ int64, _ int) (*imagefile.Info, error) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		return nil, err
	}
	return imagefile.Process(&b, tmp, 1<<20, 100, 100)
}

type deletingPut struct {
	storage.Store
	beforePut func()
}

func (s deletingPut) Put(ctx context.Context, key string, r io.Reader, size int64, mime string) error {
	if strings.HasSuffix(key, ".preview.png") {
		s.beforePut()
	}
	return s.Store.Put(ctx, key, r, size, mime)
}

func TestPreviewWorkerDeletionDuringPut(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	s := store.New(database)
	u := &model.User{ID: "u", Email: "worker@example.test", PasswordHash: "hash", Role: "user", Status: "active", QuotaBytes: 1 << 20}
	if err := s.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{ID: model.DefaultBucketID, Enabled: true, IsDefault: true}); err != nil {
		t.Fatal(err)
	}
	img := &model.Image{ID: "i", UserID: u.ID, BucketID: model.DefaultBucketID, ObjectKey: "i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.svg", MIME: "image/svg+xml", SizeBytes: 3, Width: 2, Height: 2, SHA256: "test", Visibility: "public"}
	if err := s.InsertImage(ctx, img); err != nil {
		t.Fatal(err)
	}
	s.ReconcileUserUsage(ctx)
	s.ReconcileStorageBucketUsage(ctx)
	objects := storage.NewMemory()
	if err := objects.Put(ctx, img.ObjectKey, strings.NewReader("svg"), 3, img.MIME); err != nil {
		t.Fatal(err)
	}
	wrapper := deletingPut{Store: objects, beforePut: func() {
		if _, err := s.SoftDeleteImage(ctx, u.ID, img.ID); err != nil {
			t.Fatal(err)
		}
		// Simulate the cleanup worker finishing before the in-flight PUT commits.
		pending, err := s.PendingDeletes(ctx, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pending {
			objects.Delete(ctx, p.ObjectKey)
			s.RemovePendingDelete(ctx, p.ObjectKey, p.BucketID)
		}
	}}
	m := Media{Store: s, Buckets: &mapBuckets{def: wrapper, stores: map[string]storage.Store{model.DefaultBucketID: wrapper}}, Client: previewConverter{}, TempDir: dir, MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	m.RunOnce(ctx)
	pending, err := s.PendingDeletes(ctx, 20)
	if err != nil || len(pending) != 1 || !strings.HasSuffix(pending[0].ObjectKey, ".preview.png") {
		t.Fatalf("late PUT not queued: %+v %v", pending, err)
	}
	u, err = s.UserByID(ctx, u.ID)
	if err != nil || u.UsedBytes != 0 {
		t.Fatal("quota leaked", u, err)
	}
}

func setupMediaFixture(t *testing.T, quotaBytes, bucketMaxBytes int64, body string, declaredSize int64) (*store.Store, *storage.Memory, *model.User, *model.Image, func()) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(database)
	u := &model.User{ID: "u", Email: "worker@example.test", PasswordHash: "hash", Role: "user", Status: "active", QuotaBytes: quotaBytes}
	if err := s.CreateUser(ctx, u); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{ID: model.DefaultBucketID, MaxBytes: bucketMaxBytes, Enabled: true, IsDefault: true}); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if bucketMaxBytes > 0 {
		if _, err := s.DB().ExecContext(ctx, `UPDATE storage_buckets SET max_bytes = ? WHERE id = ?`, bucketMaxBytes, model.DefaultBucketID); err != nil {
			database.Close()
			t.Fatal(err)
		}
	}
	img := &model.Image{
		ID: "i", UserID: u.ID, BucketID: model.DefaultBucketID,
		ObjectKey: "i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.svg", MIME: "image/svg+xml",
		SizeBytes: declaredSize, Width: 2, Height: 2, SHA256: "test", Visibility: "public",
	}
	if err := s.InsertImage(ctx, img); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := s.ReconcileUserUsage(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := s.ReconcileStorageBucketUsage(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	objects := storage.NewMemory()
	if err := objects.Put(ctx, img.ObjectKey, strings.NewReader(body), int64(len(body)), img.MIME); err != nil {
		database.Close()
		t.Fatal(err)
	}
	return s, objects, u, img, func() { database.Close() }
}

func mediaJobState(t *testing.T, s *store.Store, imageID string) (state string, attempts int) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT state, attempts FROM media_jobs WHERE image_id = ?`, imageID).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	return state, attempts
}

func TestMediaProcessCreatesMissingTempDir(t *testing.T) {
	s, objects, _, _, closeDB := setupMediaFixture(t, 1<<20, 0, "svg", 3)
	defer closeDB()

	missingTemp := filepath.Join(t.TempDir(), "nested", "missing", "tmp")
	m := Media{
		Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
		Client: previewConverter{}, TempDir: missingTemp, MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	m.RunOnce(context.Background())

	if _, err := os.Stat(missingTemp); err != nil {
		t.Fatalf("TempDir not created: %v", err)
	}
	state, _ := mediaJobState(t, s, "i")
	if state != "ready" {
		t.Fatalf("job state = %q, want ready", state)
	}
}

func TestMediaQuotaAndBucketCapacityAreTransient(t *testing.T) {
	t.Run("user quota exceeded retries then succeeds", func(t *testing.T) {
		s, objects, u, img, closeDB := setupMediaFixture(t, 3, 0, "svg", 3)
		defer closeDB()
		m := Media{
			Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
			Client: previewConverter{}, TempDir: t.TempDir(), MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		m.RunOnce(context.Background())
		state, attempts := mediaJobState(t, s, img.ID)
		if state != "pending" || attempts != 1 {
			t.Fatalf("state=%q attempts=%d, want pending/1", state, attempts)
		}
		if _, err := s.DB().Exec(`UPDATE users SET quota_bytes = ? WHERE id = ?`, 1<<20, u.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE media_jobs SET next_attempt = 0 WHERE image_id = ?`, img.ID); err != nil {
			t.Fatal(err)
		}
		m.RunOnce(context.Background())
		state, _ = mediaJobState(t, s, img.ID)
		if state != "ready" {
			t.Fatalf("state after quota freed = %q, want ready", state)
		}
	})

	t.Run("bucket capacity exceeded retries then succeeds", func(t *testing.T) {
		s, objects, _, img, closeDB := setupMediaFixture(t, 1<<20, 3, "svg", 3)
		defer closeDB()
		m := Media{
			Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
			Client: previewConverter{}, TempDir: t.TempDir(), MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		m.RunOnce(context.Background())
		state, attempts := mediaJobState(t, s, img.ID)
		if state != "pending" || attempts != 1 {
			t.Fatalf("state=%q attempts=%d, want pending/1", state, attempts)
		}
		if _, err := s.DB().Exec(`UPDATE storage_buckets SET max_bytes = ? WHERE id = ?`, 1<<20, model.DefaultBucketID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE media_jobs SET next_attempt = 0 WHERE image_id = ?`, img.ID); err != nil {
			t.Fatal(err)
		}
		m.RunOnce(context.Background())
		state, _ = mediaJobState(t, s, img.ID)
		if state != "ready" {
			t.Fatalf("state after bucket capacity freed = %q, want ready", state)
		}
	})
}

func TestMediaShortReadVsOversize(t *testing.T) {
	t.Run("short read is transient UnexpectedEOF", func(t *testing.T) {
		s, objects, _, img, closeDB := setupMediaFixture(t, 1<<20, 0, "short", 100)
		defer closeDB()
		m := Media{
			Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
			Client: previewConverter{}, TempDir: t.TempDir(), MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		err := m.process(context.Background(), store.MediaJob{ImageID: img.ID})
		if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, imagefile.ErrTooLarge) {
			t.Fatalf("short read err = %v, want io.ErrUnexpectedEOF", err)
		}
		m.RunOnce(context.Background())
		state, attempts := mediaJobState(t, s, img.ID)
		if state != "pending" || attempts != 1 {
			t.Fatalf("short read state=%q attempts=%d, want pending/1", state, attempts)
		}
	})

	t.Run("oversize beyond img.SizeBytes is permanent ErrTooLarge", func(t *testing.T) {
		s, objects, _, img, closeDB := setupMediaFixture(t, 1<<20, 0, strings.Repeat("x", 20), 10)
		defer closeDB()
		m := Media{
			Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
			Client: previewConverter{}, TempDir: t.TempDir(), MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		err := m.process(context.Background(), store.MediaJob{ImageID: img.ID})
		if !errors.Is(err, imagefile.ErrTooLarge) {
			t.Fatalf("oversize err = %v, want ErrTooLarge", err)
		}
		m.RunOnce(context.Background())
		state, attempts := mediaJobState(t, s, img.ID)
		if state != "failed" || attempts != 1 {
			t.Fatalf("oversize state=%q attempts=%d, want failed/1", state, attempts)
		}
	})

	t.Run("oversize beyond m.MaxBytes is permanent ErrTooLarge", func(t *testing.T) {
		s, objects, _, img, closeDB := setupMediaFixture(t, 1<<20, 0, strings.Repeat("x", 50), 50)
		defer closeDB()
		m := Media{
			Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
			Client: previewConverter{}, TempDir: t.TempDir(), MaxBytes: 20, MaxPixels: 100, MaxDim: 100,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		err := m.process(context.Background(), store.MediaJob{ImageID: img.ID})
		if !errors.Is(err, imagefile.ErrTooLarge) {
			t.Fatalf("oversize err = %v, want ErrTooLarge", err)
		}
		m.RunOnce(context.Background())
		state, attempts := mediaJobState(t, s, img.ID)
		if state != "failed" || attempts != 1 {
			t.Fatalf("oversize state=%q attempts=%d, want failed/1", state, attempts)
		}
	})
}

type panicOnceConverter struct {
	calls atomic.Int64
	done  chan struct{}
}

func (c *panicOnceConverter) Convert(ctx context.Context, p, f, tmp string, mp int64, md int) (*imagefile.Info, error) {
	if c.calls.Add(1) == 1 {
		panic("boom in converter")
	}
	info, err := (previewConverter{}).Convert(ctx, p, f, tmp, mp, md)
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return info, err
}

func TestMediaRunRecoversFromPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, objects, u, _, closeDB := setupMediaFixture(t, 1<<20, 0, "svg", 3)
	defer closeDB()

	// Add a second job that will run on the next tick after job 1 panics.
	img2 := &model.Image{
		ID: "i2", UserID: u.ID, BucketID: model.DefaultBucketID,
		ObjectKey: "i/2026/11/bbbbbbbbbbbbbbbbbbbbbbbbbb.svg", MIME: "image/svg+xml",
		SizeBytes: 3, Width: 2, Height: 2, SHA256: "test2", Visibility: "public",
	}
	if err := s.InsertImage(ctx, img2); err != nil {
		t.Fatal(err)
	}
	if err := objects.Put(ctx, img2.ObjectKey, strings.NewReader("svg"), 3, img2.MIME); err != nil {
		t.Fatal(err)
	}

	var logs syncBuffer
	conv := &panicOnceConverter{done: make(chan struct{})}
	m := Media{
		Store: s, Buckets: &mapBuckets{def: objects, stores: map[string]storage.Store{model.DefaultBucketID: objects}},
		Client: conv, Interval: 10 * time.Millisecond, TempDir: t.TempDir(),
		MaxBytes: 1 << 20, MaxPixels: 100, MaxDim: 100,
		Log: slog.New(slog.NewTextHandler(&logs, nil)),
	}
	doneRun := make(chan struct{})
	go func() {
		defer close(doneRun)
		m.Run(ctx)
	}()

	select {
	case <-conv.done:
	case <-time.After(3 * time.Second):
		t.Fatal("media worker did not continue after panic")
	}
	cancel()
	<-doneRun

	out := logs.String()
	if !strings.Contains(out, "media worker panic") || !strings.Contains(out, "boom in converter") || !strings.Contains(out, "stack=") {
		t.Fatalf("missing panic/stack log in: %s", out)
	}
	// Verify nil Log also safely recovers without double-panic.
	mNil := Media{Store: s, Client: &panicOnceConverter{done: make(chan struct{})}}
	mNil.runOnceSafe(context.Background())
}
