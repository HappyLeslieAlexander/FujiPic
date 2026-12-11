-- preview_bytes remains the total reservation for both objects, so existing
-- reconciliation, bulk deletion and physical deletion account for the pair.
ALTER TABLE media_jobs ADD COLUMN thumb_key TEXT NOT NULL DEFAULT '';
ALTER TABLE media_jobs ADD COLUMN thumb_bytes INTEGER NOT NULL DEFAULT 0 CHECK(thumb_bytes BETWEEN 0 AND preview_bytes);
CREATE UNIQUE INDEX media_thumb_key ON media_jobs(thumb_key) WHERE thumb_key<>'';

CREATE TRIGGER image_thumb_physical_delete BEFORE DELETE ON images
BEGIN
 INSERT OR IGNORE INTO pending_deletes(object_key,bucket_id,created_at)
 SELECT thumb_key,COALESCE(NULLIF(OLD.bucket_id,''),'bkt_default'),unixepoch()
 FROM media_jobs WHERE image_id=OLD.id AND thumb_key<>'';
 INSERT OR IGNORE INTO cdn_purges(url,created_at)
 SELECT o.base_url || '/' || j.thumb_key,unixepoch() FROM cdn_purge_origins o,media_jobs j
 WHERE j.image_id=OLD.id AND j.thumb_key<>'';
END;
