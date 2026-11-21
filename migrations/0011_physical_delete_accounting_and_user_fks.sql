-- Deduct original image size from user and bucket counters on physical deletion
-- of active rows (soft-deleted rows already released their bytes).
CREATE TRIGGER image_physical_delete_usage
BEFORE DELETE ON images
FOR EACH ROW WHEN OLD.deleted_at IS NULL
BEGIN
  UPDATE users
  SET used_bytes = MAX(0, used_bytes - OLD.size_bytes)
  WHERE id = OLD.user_id;
  UPDATE storage_buckets
  SET used_bytes = MAX(0, used_bytes - OLD.size_bytes)
  WHERE id = COALESCE(NULLIF(OLD.bucket_id, ''), 'bkt_default');
END;

-- Allow deleting users without failing on historical invite or audit_log FKs.
CREATE TABLE invites_v2 (
  code       TEXT PRIMARY KEY,
  created_by TEXT REFERENCES users(id) ON DELETE SET NULL,
  used_by    TEXT REFERENCES users(id) ON DELETE SET NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER,
  max_uses   INTEGER NOT NULL DEFAULT 1 CHECK (max_uses >= 0),
  use_count  INTEGER NOT NULL DEFAULT 0 CHECK (use_count >= 0)
);

INSERT INTO invites_v2(code, created_by, used_by, created_at, expires_at, max_uses, use_count)
SELECT code, created_by, used_by, created_at, expires_at, max_uses, use_count FROM invites;

DROP TABLE invites;
ALTER TABLE invites_v2 RENAME TO invites;

CREATE TABLE audit_logs_v2 (
  id         TEXT PRIMARY KEY,
  actor_id   TEXT REFERENCES users(id) ON DELETE SET NULL,
  action     TEXT NOT NULL,
  target     TEXT,
  ip         TEXT,
  meta       TEXT,
  created_at INTEGER NOT NULL
);

INSERT INTO audit_logs_v2(id, actor_id, action, target, ip, meta, created_at)
SELECT id, actor_id, action, target, ip, meta, created_at FROM audit_logs;

DROP TABLE audit_logs;
ALTER TABLE audit_logs_v2 RENAME TO audit_logs;

CREATE INDEX idx_audit_created ON audit_logs(created_at DESC);
