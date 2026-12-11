package store

import (
	"context"
	"errors"
	"math"
	"testing"

	"fujipic/internal/model"
)

func mediaFixture(t *testing.T) (*Store, *model.Image) {
	t.Helper()
	s := newTestStore(t)
	u := newUser(t, s, "media@example.test", "user")
	if _, err := s.db.Exec(`UPDATE users SET quota_bytes=1000 WHERE id=?`, u.ID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true}); err != nil {
		t.Fatal(err)
	}
	img := &model.Image{ID: "img_media", UserID: u.ID, BucketID: model.DefaultBucketID, ObjectKey: "i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.svg", MIME: "image/svg+xml", SizeBytes: 100, Width: 10, Height: 10, SHA256: "media", Visibility: "public", CreatedAt: 1}
	if err := s.InsertImage(ctx, img); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUserUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileStorageBucketUsage(ctx); err != nil {
		t.Fatal(err)
	}
	return s, img
}

func TestPreviewLifecycleAndAtomicDeletion(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := "i/2026/11/preview.png"
	thumb := "i/2026/11/thumb.png"
	if err := s.ReservePreviewPair(ctx, *j, key, 30, thumb, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewImage(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatal("unpublished preview visible", err)
	}
	if err := s.CompletePreview(ctx, *j); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUserUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileStorageBucketUsage(ctx); err != nil {
		t.Fatal(err)
	}
	u, _ := s.UserByID(ctx, img.UserID)
	b, _ := s.StorageBucketByID(ctx, img.BucketID)
	if u.UsedBytes != 140 || b.UsedBytes != 140 {
		t.Fatalf("usage %d/%d", u.UsedBytes, b.UsedBytes)
	}
	p, err := s.PreviewImage(ctx, key)
	if err != nil || p.MIME != "image/png" || p.SizeBytes != 30 {
		t.Fatal(p, err)
	}
	for range 2 {
		if _, err := s.SoftDeleteImageWithPurge(ctx, img.UserID, img.ID, "https://images.test", "https://alias.test"); err != nil {
			t.Fatal(err)
		}
	}
	u, _ = s.UserByID(ctx, img.UserID)
	b, _ = s.StorageBucketByID(ctx, img.BucketID)
	if u.UsedBytes != 0 || b.UsedBytes != 0 {
		t.Fatalf("deletion usage %d/%d", u.UsedBytes, b.UsedBytes)
	}
	if _, err := s.PreviewImage(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted preview visible", err)
	}
	pending, err := s.PendingDeletes(ctx, 20)
	if err != nil || len(pending) != 3 {
		t.Fatal(pending, err)
	}
	purges, err := s.PendingCDNPurges(ctx, 20)
	if err != nil || len(purges) != 6 {
		t.Fatal(purges, err)
	}
}

func TestRetryPreviewChecksOwnerAndState(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	for _, reason := range []string{"unsupported", "quota"} {
		if _, err := s.db.Exec(`UPDATE media_jobs SET state='failed',error=?,attempts=3 WHERE image_id=?`, reason, img.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.RetryPreview(ctx, "another-user", img.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("non-owner retry", err)
		}
		err := s.RetryPreview(ctx, img.UserID, img.ID)
		if reason == "unsupported" {
			if !errors.Is(err, ErrNotFound) {
				t.Fatal("permanent failure retry", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RetryPreview(ctx, img.UserID, img.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("duplicate retry", err)
		}
		job, err := s.ClaimMedia(ctx)
		if err != nil || job.Attempts != 1 {
			t.Fatal("retry did not start fresh", job, err)
		}
	}
}

func TestPreviewLeaseRecoveryAndDeletionRace(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReservePreview(ctx, *j, "old-preview", 40); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE media_jobs SET lease_until=0`); err != nil {
		t.Fatal(err)
	}
	newJob, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if newJob.Lease == j.Lease || newJob.Attempts != 2 {
		t.Fatal("lease not rotated")
	}
	if err := s.CompletePreview(ctx, *j); !errors.Is(err, ErrConflict) {
		t.Fatal("stale worker published", err)
	}
	u, _ := s.UserByID(ctx, img.UserID)
	if u.UsedBytes != 100 {
		t.Fatal("abandoned reservation leaked")
	}
	if pending, _ := s.HasPendingDelete(ctx, "old-preview", img.BucketID); !pending {
		t.Fatal("abandoned object not queued")
	}
	if err := s.ReservePreview(ctx, *newJob, "new-preview", 30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SoftDeleteImage(ctx, img.UserID, img.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CompletePreview(ctx, *newJob); !errors.Is(err, ErrConflict) {
		t.Fatal("deleted image resurrected", err)
	}
	u, _ = s.UserByID(ctx, img.UserID)
	if u.UsedBytes != 0 {
		t.Fatal("reservation not released on deletion")
	}
}

func TestPreviewQuotaAndFailedJobs(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET quota_bytes=110 WHERE id=?`, img.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReservePreview(ctx, *j, "too-large", 20); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatal(err)
	}
	m, _ := s.MediaStatus(ctx, img.ID)
	if m.PreviewBytes != 0 || m.PreviewKey != "" {
		t.Fatal("failed reservation persisted")
	}
	if err := s.FailPreview(ctx, *j, true); err != nil {
		t.Fatal(err)
	}
	m, _ = s.MediaStatus(ctx, img.ID)
	if m.State != "failed" {
		t.Fatal(m)
	}
	if _, err := s.ClaimMedia(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal("permanent failure retried")
	}
	if _, err := s.ImageByID(ctx, img.UserID, img.ID); err != nil {
		t.Fatal("original lost", err)
	}
}

func TestClaimMediaContinuesPastRetiredJobs(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()

	// Seed 2 expired processing jobs with attempts=3 (one with an active preview reservation)
	// and 1 pending job with attempts=3, plus 1 pending job with attempts=0 and 1 expired with attempts=2.
	insertImg := func(id, sha string) {
		t.Helper()
		extra := &model.Image{
			ID: id, UserID: img.UserID, BucketID: model.DefaultBucketID,
			ObjectKey: "i/2026/11/" + id + ".svg", OriginalName: id + ".svg",
			MIME: "image/svg+xml", SizeBytes: 100, Width: 10, Height: 10,
			SHA256: sha, Visibility: "public", CreatedAt: 1,
		}
		if err := s.InsertImage(ctx, extra); err != nil {
			t.Fatal(err)
		}
	}
	insertImg("img_ret_1", "sha-ret-1")
	insertImg("img_ret_2", "sha-ret-2")
	insertImg("img_valid_0", "sha-val-0")
	insertImg("img_valid_2", "sha-val-2")

	// Give img_media a reserved preview and set it to expired attempts=3.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media_jobs SET state='processing', attempts=3, next_attempt=1, lease='old1', lease_until=1, preview_key='i/2026/11/abandoned.preview.png', preview_bytes=55 WHERE image_id=?`,
		img.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET used_bytes=used_bytes+55 WHERE id=?`, img.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE storage_buckets SET used_bytes=used_bytes+55 WHERE id=?`, model.DefaultBucketID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media_jobs SET state='processing', attempts=3, next_attempt=2, lease='old2', lease_until=1 WHERE image_id='img_ret_1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media_jobs SET state='pending', attempts=3, next_attempt=3 WHERE image_id='img_ret_2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media_jobs SET state='pending', attempts=0, next_attempt=4 WHERE image_id='img_valid_0'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE media_jobs SET state='processing', attempts=2, next_attempt=5, lease='old5', lease_until=1 WHERE image_id='img_valid_2'`); err != nil {
		t.Fatal(err)
	}

	// Single ClaimMedia call must retire the 3 attempts>=3 jobs and claim img_valid_0.
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatalf("ClaimMedia: %v", err)
	}
	if j.ImageID != "img_valid_0" || j.Attempts != 1 {
		t.Fatalf("claimed = %+v, want img_valid_0 with Attempts=1", j)
	}
	for _, retiredID := range []string{img.ID, "img_ret_1", "img_ret_2"} {
		m, err := s.MediaStatus(ctx, retiredID)
		if err != nil || m.State != "failed" || m.PreviewKey != "" || m.PreviewBytes != 0 {
			t.Fatalf("retired job %s = %+v, err=%v", retiredID, m, err)
		}
	}
	if pending, err := s.HasPendingDelete(ctx, "i/2026/11/abandoned.preview.png", model.DefaultBucketID); err != nil || !pending {
		t.Fatalf("abandoned preview not queued for delete: %v, %v", pending, err)
	}
	u, err := s.UserByID(ctx, img.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if u.UsedBytes != 100 {
		t.Fatalf("user used_bytes after releasing abandoned preview = %d, want 100", u.UsedBytes)
	}

	// Next ClaimMedia claims img_valid_2 (attempts 2 -> 3).
	j2, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatalf("second ClaimMedia: %v", err)
	}
	if j2.ImageID != "img_valid_2" || j2.Attempts != 3 {
		t.Fatalf("second claimed = %+v, want img_valid_2 with Attempts=3", j2)
	}

	// Expire j2 and verify next ClaimMedia retires it and returns ErrNotFound when nothing else remains.
	if _, err := s.db.ExecContext(ctx, `UPDATE media_jobs SET lease_until=1 WHERE image_id='img_valid_2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimMedia(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exhausted queue ClaimMedia = %v, want ErrNotFound", err)
	}
	m2, err := s.MediaStatus(ctx, "img_valid_2")
	if err != nil || m2.State != "failed" {
		t.Fatalf("img_valid_2 status = %+v, %v", m2, err)
	}

	// Canceled context must return ctx.Err().
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ClaimMedia(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ClaimMedia = %v, want context.Canceled", err)
	}
}

func TestReservePreviewUnlimitedBucketOverflow(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()

	if _, err := s.db.ExecContext(ctx, `UPDATE users SET quota_bytes=? WHERE id=?`, int64(math.MaxInt64), img.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE storage_buckets SET max_bytes=0, used_bytes=? WHERE id=?`, int64(math.MaxInt64-10), model.DefaultBucketID); err != nil {
		t.Fatal(err)
	}

	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Exceeding MaxInt64 on unlimited bucket must return ErrBucketCapacity and roll back user + media_jobs.
	if err := s.ReservePreview(ctx, *j, "i/2026/11/overflow.preview.png", 20); !errors.Is(err, ErrBucketCapacity) {
		t.Fatalf("overflow ReservePreview = %v, want ErrBucketCapacity", err)
	}
	m, err := s.MediaStatus(ctx, img.ID)
	if err != nil || m.PreviewKey != "" || m.PreviewBytes != 0 {
		t.Fatalf("media_jobs mutated on rolled-back ReservePreview: %+v, %v", m, err)
	}
	u, err := s.UserByID(ctx, img.UserID)
	if err != nil || u.UsedBytes != 100 {
		t.Fatalf("user used_bytes mutated on rolled-back ReservePreview: %+v, %v", u, err)
	}
	var bucketType string
	var bucketUsed int64
	if err := s.db.QueryRowContext(ctx, `SELECT typeof(used_bytes), used_bytes FROM storage_buckets WHERE id=?`, model.DefaultBucketID).Scan(&bucketType, &bucketUsed); err != nil {
		t.Fatal(err)
	}
	if bucketType != "integer" || bucketUsed != math.MaxInt64-10 {
		t.Fatalf("bucket used_bytes = (%s, %d), want (integer, MaxInt64-10)", bucketType, bucketUsed)
	}

	// Exact boundary (size = 10 -> used_bytes == MaxInt64) succeeds.
	if err := s.ReservePreview(ctx, *j, "i/2026/11/boundary.preview.png", 10); err != nil {
		t.Fatalf("exact boundary ReservePreview: %v", err)
	}
	b, err := s.StorageBucketByID(ctx, model.DefaultBucketID)
	if err != nil || b.UsedBytes != math.MaxInt64 {
		t.Fatalf("bucket after exact boundary = %+v, %v", b, err)
	}

	// User quota overflow check (quota_bytes = MaxInt64, used_bytes = MaxInt64-5, size = 6) also fails cleanly.
	extra := &model.Image{
		ID: "img_uoverflow", UserID: img.UserID, BucketID: model.DefaultBucketID,
		ObjectKey: "i/2026/11/uov.svg", OriginalName: "uov.svg",
		MIME: "image/svg+xml", SizeBytes: 10, Width: 10, Height: 10,
		SHA256: "sha-uov", Visibility: "public", CreatedAt: 1,
	}
	if err := s.InsertImage(ctx, extra); err != nil {
		t.Fatal(err)
	}
	j2, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET used_bytes=? WHERE id=?`, int64(math.MaxInt64-5), img.UserID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReservePreview(ctx, *j2, "i/2026/11/uov.preview.png", 6); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("user quota MaxInt64 overflow = %v, want ErrQuotaExceeded", err)
	}
}
