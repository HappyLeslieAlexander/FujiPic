package store

import (
	"context"
	"math"
	"path"
	"strings"

	"fujipic/internal/id"
)

type LegacyThumbnail struct {
	ImageID, BucketID, PreviewKey, ThumbKey string
	PreviewBytes                            int64
	Attempts                                int
}

// next_attempt doubles as a lease. Each attempt stages a different object;
// replacing an expired lease can never overwrite a published thumbnail.
func (s *Store) ClaimLegacyThumbnail(ctx context.Context) (*LegacyThumbnail, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var j LegacyThumbnail
	var previous, original string
	err = tx.QueryRowContext(ctx, `SELECT b.image_id,b.bucket_id,b.attempts,b.staged_key,j.preview_key,j.preview_bytes,i.object_key FROM thumbnail_backfill b JOIN media_jobs j ON j.image_id=b.image_id JOIN images i ON i.id=b.image_id WHERE b.next_attempt<=? AND i.deleted_at IS NULL ORDER BY b.next_attempt,b.image_id LIMIT 1`, now()).Scan(&j.ImageID, &j.BucketID, &j.Attempts, &previous, &j.PreviewKey, &j.PreviewBytes, &original)
	if isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if previous != "" {
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO pending_deletes(object_key,bucket_id,created_at) VALUES(?,?,?)`, previous, j.BucketID, now()); err != nil {
			return nil, err
		}
	}
	if j.Attempts >= 3 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM thumbnail_backfill WHERE image_id=?`, j.ImageID); err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	j.ThumbKey = strings.TrimSuffix(original, path.Ext(original)) + "-" + id.Random(16) + ".thumb.png"
	j.Attempts++
	_, err = tx.ExecContext(ctx, `UPDATE thumbnail_backfill SET staged_key=?,next_attempt=?,attempts=? WHERE image_id=?`, j.ThumbKey, now()+300, j.Attempts, j.ImageID)
	if err != nil {
		return nil, err
	}
	return &j, tx.Commit()
}

// FinishLegacyThumbnail publishes only the extra object. Its bytes and both
// quota counters become visible in the same transaction. Zero bytes means
// that serving the existing preview is already optimal.
func (s *Store) FinishLegacyThumbnail(ctx context.Context, j *LegacyThumbnail, size int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE thumbnail_backfill SET staged_key='' WHERE image_id=? AND staged_key=? AND next_attempt>?`, j.ImageID, j.ThumbKey, now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	if size != 0 {
		if size < 0 || size >= j.PreviewBytes {
			return ErrConflict
		}
		res, err = tx.ExecContext(ctx, `UPDATE media_jobs SET thumb_key=?,thumb_bytes=?,preview_bytes=preview_bytes+? WHERE image_id=? AND state='ready' AND preview_key=? AND thumb_key='' AND preview_bytes<=? AND EXISTS(SELECT 1 FROM images WHERE id=? AND deleted_at IS NULL)`, j.ThumbKey, size, size, j.ImageID, j.PreviewKey, math.MaxInt64-size, j.ImageID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrConflict
		}
		if err = chargePreviewBytes(ctx, tx, j.ImageID, size); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM thumbnail_backfill WHERE image_id=?`, j.ImageID); err != nil {
		return err
	}
	return tx.Commit()
}
