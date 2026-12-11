package store

import (
	"context"
	"database/sql"
	"math"
	"strings"

	"fujipic/internal/id"
	"fujipic/internal/model"
)

type MediaStatus struct {
	State        string `json:"state"`
	PreviewKey   string `json:"-"`
	ThumbKey     string `json:"-"`
	ThumbBytes   int64  `json:"-"`
	Failure      string `json:"-"`
	PreviewBytes int64  `json:"size"`
}

type MediaJob struct {
	ImageID, Lease string
	Attempts       int
}

// Admission contention is not a decoder failure and must not exhaust retries.
func (s *Store) DeferPreview(ctx context.Context, j MediaJob) error {
	res, err := s.db.ExecContext(ctx, `UPDATE media_jobs SET state='pending', attempts=MAX(0,attempts-1),next_attempt=?,lease='',lease_until=0 WHERE image_id=? AND lease=? AND state='processing' AND preview_key=''`, now()+5, j.ImageID, j.Lease)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Store) MediaStatus(ctx context.Context, imageID string) (MediaStatus, error) {
	var m MediaStatus
	err := s.db.QueryRowContext(ctx, `SELECT state,preview_key,preview_bytes-thumb_bytes,thumb_key,thumb_bytes,error FROM media_jobs WHERE image_id=?`, imageID).Scan(&m.State, &m.PreviewKey, &m.PreviewBytes, &m.ThumbKey, &m.ThumbBytes, &m.Failure)
	if isNoRows(err) {
		return MediaStatus{State: "ready"}, nil
	}
	return m, err
}

func (s *Store) PreviewImage(ctx context.Context, key string) (*model.Image, error) {
	var imageID string
	err := s.db.QueryRowContext(ctx, `SELECT image_id FROM media_jobs WHERE state='ready' AND ((preview_key<>'' AND preview_key=?) OR (thumb_key<>'' AND thumb_key=?))`, key, key).Scan(&imageID)
	if isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	img, err := s.AdminImageByID(ctx, imageID)
	if err != nil {
		return nil, err
	}
	if img.DeletedAt != nil {
		return nil, ErrNotFound
	}
	m, err := s.MediaStatus(ctx, imageID)
	if err != nil {
		return nil, err
	}
	if m.State != "ready" || (m.PreviewKey != key && m.ThumbKey != key) {
		return nil, ErrNotFound
	}
	img.ObjectKey, img.MIME, img.SizeBytes = key, "image/png", m.PreviewBytes
	if key == m.ThumbKey {
		img.SizeBytes = m.ThumbBytes
	}
	return img, nil
}

// A lease is longer than the entire bounded conversion operation. Every write
// checks its token; an expired worker can never publish a newer worker's output.
func (s *Store) ClaimMedia(ctx context.Context) (*MediaJob, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		j, retired, err := s.claimMediaOnce(ctx)
		if err != nil {
			return nil, err
		}
		if !retired {
			return j, nil
		}
	}
}

func (s *Store) claimMediaOnce(ctx context.Context) (*MediaJob, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	ts := now()
	if _, err = tx.ExecContext(ctx, `UPDATE media_jobs SET next_attempt=next_attempt WHERE image_id=(SELECT image_id FROM media_jobs WHERE (state='pending' AND next_attempt<=?) OR (state='processing' AND lease_until<?) LIMIT 1)`, ts, ts); err != nil {
		return nil, false, err
	}
	var j MediaJob
	err = tx.QueryRowContext(ctx, `SELECT j.image_id,j.attempts FROM media_jobs j JOIN images i ON i.id=j.image_id WHERE i.deleted_at IS NULL AND ((j.state='pending' AND j.next_attempt<=?) OR (j.state='processing' AND j.lease_until<?)) ORDER BY j.next_attempt,j.image_id LIMIT 1`, ts, ts).Scan(&j.ImageID, &j.Attempts)
	if isNoRows(err) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if err := releaseMediaTx(ctx, tx, j.ImageID); err != nil {
		return nil, false, err
	}
	if j.Attempts >= 3 {
		_, err = tx.ExecContext(ctx, `UPDATE media_jobs SET state='failed',error='attempt limit',lease='',lease_until=0 WHERE image_id=?`, j.ImageID)
		if err != nil {
			return nil, false, err
		}
		if err = tx.Commit(); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	j.Lease = id.Random(24)
	j.Attempts++
	_, err = tx.ExecContext(ctx, `UPDATE media_jobs SET state='processing',lease=?,lease_until=?,attempts=attempts+1 WHERE image_id=?`, j.Lease, ts+300, j.ImageID)
	if err != nil {
		return nil, false, err
	}
	return &j, false, tx.Commit()
}

// Release an abandoned reservation and durably queue its unique object key.
func releaseMediaTx(ctx context.Context, tx *sql.Tx, imageID string) error {
	var key, thumb, user, bucket string
	var size int64
	err := tx.QueryRowContext(ctx, `SELECT j.preview_key,j.thumb_key,j.preview_bytes,i.user_id,COALESCE(NULLIF(i.bucket_id,''),'bkt_default') FROM media_jobs j JOIN images i ON i.id=j.image_id WHERE j.image_id=?`, imageID).Scan(&key, &thumb, &size, &user, &bucket)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, key := range []string{key, thumb} {
		if key == "" {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO pending_deletes(object_key,bucket_id,created_at) VALUES(?,?,?)`, key, bucket, now()); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE users SET used_bytes=MAX(0,used_bytes-?) WHERE id=?`, size, user); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE storage_buckets SET used_bytes=MAX(0,used_bytes-?) WHERE id=?`, size, bucket); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE media_jobs SET preview_key='',preview_bytes=0,thumb_key='',thumb_bytes=0 WHERE image_id=?`, imageID)
	return err
}

func (s *Store) ReservePreview(ctx context.Context, j MediaJob, key string, size int64) error {
	return s.ReservePreviewPair(ctx, j, key, size, "", 0)
}

func (s *Store) ReservePreviewPair(ctx context.Context, j MediaJob, key string, size int64, thumb string, thumbSize int64) error {
	if size <= 0 || thumbSize < 0 || (thumb == "") != (thumbSize == 0) || size > math.MaxInt64-thumbSize {
		return ErrQuotaExceeded
	}
	size += thumbSize
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE media_jobs SET preview_key=?,preview_bytes=?,thumb_key=?,thumb_bytes=? WHERE image_id=? AND lease=? AND lease_until>? AND state='processing' AND preview_key='' AND EXISTS(SELECT 1 FROM images WHERE id=? AND deleted_at IS NULL)`, key, size, thumb, thumbSize, j.ImageID, j.Lease, now(), j.ImageID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	if err := chargePreviewBytes(ctx, tx, j.ImageID, size); err != nil {
		return err
	}
	return tx.Commit()
}

func chargePreviewBytes(ctx context.Context, tx *sql.Tx, imageID string, size int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE users SET used_bytes=used_bytes+? WHERE id=(SELECT user_id FROM images WHERE id=?) AND status='active' AND quota_bytes>=0 AND used_bytes<=? AND used_bytes<=quota_bytes-?`, size, imageID, math.MaxInt64-size, size)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrQuotaExceeded
	}
	res, err = tx.ExecContext(ctx, `UPDATE storage_buckets SET used_bytes=used_bytes+? WHERE id=(SELECT COALESCE(NULLIF(bucket_id,''),'bkt_default') FROM images WHERE id=?) AND enabled=1 AND used_bytes<=? AND (max_bytes=0 OR used_bytes<=max_bytes-?)`, size, imageID, math.MaxInt64-size, size)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrBucketCapacity
	}
	return nil
}

func (s *Store) CompletePreview(ctx context.Context, j MediaJob) error {
	res, err := s.db.ExecContext(ctx, `UPDATE media_jobs SET state='ready',lease='',lease_until=0,error='' WHERE image_id=? AND lease=? AND state='processing' AND lease_until>? AND preview_key<>'' AND EXISTS(SELECT 1 FROM images WHERE id=? AND deleted_at IS NULL)`, j.ImageID, j.Lease, now(), j.ImageID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Store) FailPreview(ctx context.Context, j MediaJob, permanent bool) error {
	reason := "temporary"
	if permanent {
		reason = "unsupported"
	}
	return s.FailPreviewWithReason(ctx, j, reason, permanent)
}

func (s *Store) FailPreviewWithReason(ctx context.Context, j MediaJob, reason string, permanent bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE media_jobs SET error=? WHERE image_id=? AND lease=? AND state='processing'`, reason, j.ImageID, j.Lease)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	if err = releaseMediaTx(ctx, tx, j.ImageID); err != nil {
		return err
	}
	state := "pending"
	if permanent || j.Attempts >= 3 {
		state = "failed"
	}
	_, err = tx.ExecContext(ctx, `UPDATE media_jobs SET state=?,next_attempt=?,lease='',lease_until=0 WHERE image_id=?`, state, now()+int64(j.Attempts*60), j.ImageID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Called inside the normal deletion transaction for both individual and batch
// deletion. Reservations are released once, and a converter loses its lease.
func deleteMediaTx(ctx context.Context, tx *sql.Tx, imageID string, bases []string) error {
	var key, thumb string
	err := tx.QueryRowContext(ctx, `SELECT preview_key,thumb_key FROM media_jobs WHERE image_id=?`, imageID).Scan(&key, &thumb)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, base := range bases {
		for _, key := range []string{key, thumb} {
			if base == "" || key == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cdn_purges(url,created_at) VALUES(?,?)`, strings.TrimRight(base, "/")+"/"+key, now()); err != nil {
				return err
			}
		}
	}
	if err := releaseMediaTx(ctx, tx, imageID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM media_jobs WHERE image_id=?`, imageID)
	return err
}

// Retry only recoverable failures owned by the signed-in user. The conditional
// update prevents duplicate enqueues and racing a deletion or an active lease.
func (s *Store) RetryPreview(ctx context.Context, userID, imageID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE media_jobs SET state='pending', attempts=0, next_attempt=0, error='' WHERE image_id=? AND state='failed' AND error IN ('temporary','quota','capacity','attempt limit','preview unavailable') AND EXISTS (SELECT 1 FROM images WHERE id=? AND user_id=? AND deleted_at IS NULL)`, imageID, imageID, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}
