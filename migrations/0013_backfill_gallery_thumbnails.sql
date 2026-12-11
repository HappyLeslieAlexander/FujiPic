-- Queue only existing published previews. New uploads already produce both sizes.
CREATE TABLE thumbnail_backfill (
 image_id TEXT PRIMARY KEY REFERENCES media_jobs(image_id) ON DELETE CASCADE,
 bucket_id TEXT NOT NULL,
 next_attempt INTEGER NOT NULL DEFAULT 0,
 attempts INTEGER NOT NULL DEFAULT 0,
 staged_key TEXT NOT NULL DEFAULT ''
);
CREATE INDEX thumbnail_backfill_due ON thumbnail_backfill(next_attempt,image_id);
INSERT INTO thumbnail_backfill(image_id,bucket_id)
SELECT j.image_id,COALESCE(NULLIF(i.bucket_id,''),'bkt_default') FROM media_jobs j
JOIN images i ON i.id=j.image_id WHERE i.deleted_at IS NULL AND j.state='ready'
 AND j.preview_key<>'' AND j.thumb_key='';

-- Covers image deletion (including cascades) and interrupted/replaced attempts.
CREATE TRIGGER thumbnail_backfill_remove AFTER DELETE ON thumbnail_backfill
WHEN OLD.staged_key<>'' BEGIN
 INSERT OR IGNORE INTO pending_deletes(object_key,bucket_id,created_at)
 VALUES(OLD.staged_key,OLD.bucket_id,unixepoch());
END;
