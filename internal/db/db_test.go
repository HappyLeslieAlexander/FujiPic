package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fujipic/migrations"
)

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "fujipic.db")
	ctx := context.Background()
	database, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := database.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 {
		t.Fatalf("schema version = %d", version)
	}
	for _, table := range []string{"users", "sessions", "api_tokens", "images", "storage_buckets", "invites", "pending_deletes", "cdn_purges", "audit_logs"} {
		var name string
		err := database.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil {
			t.Fatalf("table %s: %v", table, err)
		}
	}
	database.Close()

	// Re-opening must not try to recreate the schema.
	database, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	database.Close()
}

func TestExecScriptTxHandlesComplexSQL(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, filepath.Join(t.TempDir(), "complex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	script := `
CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT DEFAULT 'a;b');
-- a semicolon; in comment
CREATE TRIGGER notes_trigger AFTER INSERT ON notes
BEGIN
  UPDATE notes SET body = body || ';x' WHERE id = NEW.id;
END;
INSERT INTO notes DEFAULT VALUES;
`
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := execScriptTx(ctx, tx, script); err != nil {
		tx.Rollback()
		t.Fatalf("execScriptTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var triggerName string
	if err := database.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='trigger' AND name='notes_trigger'`).Scan(&triggerName); err != nil {
		t.Fatalf("trigger missing: %v", err)
	}
	var body string
	if err := database.QueryRowContext(ctx, `SELECT body FROM notes WHERE id = 1`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if body != "a;b;x" {
		t.Fatalf("triggered insert body = %q, want %q", body, "a;b;x")
	}
}

func TestOpenAcceptsExistingQueryParams(t *testing.T) {
	path := "file:" + filepath.Join(t.TempDir(), "shared.db") + "?cache=shared"
	database, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open with existing query params: %v", err)
	}
	defer database.Close()
	if err := database.PingContext(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open(context.Background(), ""); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestDefaultBucketPriorityMigration(t *testing.T) {
	for _, oldPriority := range []int{1000, 42, 0} {
		t.Run(fmt.Sprint(oldPriority), func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "priority.db")
			database, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			// Recreate the pre-0006 state without rewriting shipped migrations.
			if _, err := database.Exec(`DELETE FROM schema_migrations WHERE version = 6`); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`UPDATE storage_buckets SET priority = ? WHERE id = 'bkt_default'`, oldPriority); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`INSERT INTO storage_buckets(id, name, created_at, updated_at)
				VALUES('bkt_custom', 'Custom', unixepoch(), unixepoch())`); err != nil {
				t.Fatal(err)
			}
			if err := database.Close(); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				database, err := Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				defer database.Close()
				for id, want := range map[string]int{"bkt_default": oldPriority, "bkt_custom": 100} {
					if id == "bkt_default" && oldPriority == 1000 {
						want = 0
					}
					var got int
					if err := database.QueryRow(`SELECT priority FROM storage_buckets WHERE id = ?`, id).Scan(&got); err != nil {
						t.Fatal(err)
					}
					if got != want {
						t.Errorf("%s priority = %d, want %d", id, got, want)
					}
				}
			}
			check()
			check() // Reopening does not reapply the migration.
		})
	}
}

// TestExecScriptTxHandlesCaseInTrigger ensures CASE ... END expressions inside
// a trigger body are not mistaken for the trigger's closing END. Otherwise the
// splitter would terminate the CREATE TRIGGER statement at the next semicolon
// and leave an orphaned END behind.
func TestExecScriptTxHandlesCaseInTrigger(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, filepath.Join(t.TempDir(), "case-trigger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	script := `
CREATE TABLE flags (id INTEGER PRIMARY KEY, state TEXT);
CREATE TRIGGER flags_trigger AFTER INSERT ON flags
BEGIN
  UPDATE flags
     SET state = CASE
                   WHEN NEW.id % 2 = 0 THEN CASE WHEN NEW.id = 0 THEN 'zero' ELSE 'even' END
                   ELSE 'odd'
                 END
   WHERE id = NEW.id;
END;
INSERT INTO flags(state) VALUES ('new');
`
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := execScriptTx(ctx, tx, script); err != nil {
		tx.Rollback()
		t.Fatalf("execScriptTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var state string
	if err := database.QueryRowContext(ctx, `SELECT state FROM flags WHERE id = 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "odd" {
		t.Fatalf("trigger state = %q, want %q", state, "odd")
	}
}

// TestGlobalPoolMigrationPreservesLegacyBuckets applies the pre-pool schema,
// seeds per-user buckets (including colliding and reserved names), then runs
// migration 0005 and checks that no image or retry row is orphaned.
func TestGlobalPoolMigrationPreservesLegacyBuckets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-pool.db")
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	for i, name := range []string{
		"0001_init.sql",
		"0002_indexes.sql",
		"0003_pending_delete_on_image_delete.sql",
		"0004_multi_bucket.sql",
	} {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := execScriptTx(ctx, tx, string(body)); err != nil {
			tx.Rollback()
			t.Fatalf("apply %s: %v", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, i+1, time.Now().Unix()); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	if _, err := raw.ExecContext(ctx, `
INSERT INTO users(id, email, password_hash, role, status, quota_bytes, used_bytes, created_at, updated_at)
VALUES
  ('usr_1', 'one@example.com', 'hash', 'user', 'active', 1000, 0, ?, ?),
  ('usr_2', 'two@example.com', 'hash', 'user', 'active', 1000, 0, ?, ?)`, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO storage_buckets(id, user_id, name, endpoint, region, bucket, access_key_id,
                            secret_ciphertext, force_path_style, created_at, updated_at)
VALUES
  ('bkt_old_a', 'usr_1', 'shared', '', 'us-east-1', 'bucket-a', 'key', 'cipher', 0, ?, ?),
  ('bkt_old_b', 'usr_2', 'shared', '', 'eu-central-1', 'bucket-b', 'key', 'cipher', 0, ?, ?),
  ('bkt_old_c', 'usr_1', '服务器默认存储', '', 'ap-tokyo-1', 'bucket-c', 'key', 'cipher', 0, ?, ?),
  ('bkt_old_d', 'usr_2', 'shared [bkt_old_b]', '', 'us-west-2', 'bucket-d', 'key', 'cipher', 0, ?, ?)`,
		now, now, now, now, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes,
                   width, height, sha256, visibility, created_at)
VALUES
  ('img_a', 'usr_1', 'bkt_old_a', 'i/2026/11/a.png', 'a.png', 'image/png', 10, 1, 1, 'sha-a', 'public', ?),
  ('img_b', 'usr_2', 'bkt_old_b', 'i/2026/11/b.png', 'b.png', 'image/png', 20, 1, 1, 'sha-b', 'public', ?),
  ('img_default', 'usr_1', NULL, 'i/2026/11/d.png', 'd.png', 'image/png', 30, 1, 1, 'sha-d', 'public', ?),
  ('img_d', 'usr_2', 'bkt_old_d', 'i/2026/11/e.png', 'e.png', 'image/png', 40, 1, 1, 'sha-e', 'public', ?)`,
		now, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO pending_deletes(object_key, bucket_id, created_at) VALUES('i/2026/11/legacy.png', '', ?)`, now); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	database, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("migrate to global pool: %v", err)
	}
	defer database.Close()

	var version int
	if err := database.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 {
		t.Fatalf("schema version = %d, want 13", version)
	}
	var names int
	if err := database.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT name) FROM storage_buckets`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_buckets`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 5 || names != total {
		t.Fatalf("buckets = %d, distinct names = %d; want 5 unique rows", total, names)
	}
	var defaultName string
	if err := database.QueryRowContext(ctx,
		`SELECT name FROM storage_buckets WHERE id = 'bkt_default' AND is_default = 1`).Scan(&defaultName); err != nil {
		t.Fatal(err)
	}
	var renamed int
	if err := database.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM storage_buckets
		WHERE id IN ('bkt_old_b', 'bkt_old_c', 'bkt_old_d') AND name LIKE '%[bkt_old_%'`).Scan(&renamed); err != nil {
		t.Fatal(err)
	}
	if renamed != 3 {
		t.Fatalf("colliding/reserved/generated legacy names renamed = %d, want 3", renamed)
	}
	var bucketID string
	if err := database.QueryRowContext(ctx,
		`SELECT bucket_id FROM images WHERE id = 'img_a'`).Scan(&bucketID); err != nil {
		t.Fatal(err)
	}
	if bucketID != "bkt_old_a" {
		t.Fatalf("image bucket = %q, want bkt_old_a", bucketID)
	}
	if err := database.QueryRowContext(ctx,
		`SELECT bucket_id FROM images WHERE id = 'img_d'`).Scan(&bucketID); err != nil {
		t.Fatal(err)
	}
	if bucketID != "bkt_old_d" {
		t.Fatalf("renamed bucket image = %q, want bkt_old_d", bucketID)
	}
	if err := database.QueryRowContext(ctx,
		`SELECT bucket_id FROM images WHERE id = 'img_default'`).Scan(&bucketID); err != nil {
		t.Fatal(err)
	}
	if bucketID != "bkt_default" {
		t.Fatalf("default image bucket = %q, want bkt_default", bucketID)
	}
	if err := database.QueryRowContext(ctx,
		`SELECT bucket_id FROM pending_deletes WHERE object_key = 'i/2026/11/legacy.png'`).Scan(&bucketID); err != nil {
		t.Fatal(err)
	}
	if bucketID != "bkt_default" {
		t.Fatalf("pending delete bucket = %q, want bkt_default", bucketID)
	}
	var violations int
	if err := database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		t.Fatal(err)
	}
	if violations != 0 {
		t.Fatalf("foreign key violations after migration = %d", violations)
	}
	var fkEnabled int
	if err := database.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil {
		t.Fatal(err)
	}
	if fkEnabled != 1 {
		t.Fatal("foreign keys were not re-enabled after migration")
	}
}

func TestPhysicalDeleteAccountingAndUserFKMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v10-upgrade.db")
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	v10Migrations := []string{
		"0001_init.sql",
		"0002_indexes.sql",
		"0003_pending_delete_on_image_delete.sql",
		"0004_multi_bucket.sql",
		"0005_global_storage_pool.sql",
		"0006_default_bucket_priority.sql",
		"0007_invite_usage_limits.sql",
		"0008_reliable_cleanup.sql",
		"0009_media_previews.sql",
		"0010_physical_delete_purge.sql",
	}
	for i, name := range v10Migrations {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := raw.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			conn.Close()
			t.Fatal(err)
		}
		if err := execScriptTx(ctx, tx, string(body)); err != nil {
			tx.Rollback()
			conn.Close()
			t.Fatalf("apply %s: %v", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, i+1, time.Now().Unix()); err != nil {
			tx.Rollback()
			conn.Close()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		conn.Close()
	}

	now := time.Now().Unix()
	if _, err := raw.ExecContext(ctx, `
INSERT INTO users(id, email, password_hash, role, status, quota_bytes, used_bytes, created_at, updated_at)
VALUES
  ('usr_del', 'del@example.com', 'hash', 'user', 'active', 10000, 150, ?, ?),
  ('usr_keep', 'keep@example.com', 'hash', 'user', 'active', 10000, 70, ?, ?)`,
		now, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO storage_buckets(id, name, region, bucket, access_key_id, secret_ciphertext, max_bytes, used_bytes, priority, enabled, is_default, created_at, updated_at)
VALUES('bkt_custom', 'Custom', 'us-east-1', 'custom', 'ak', 'cipher', 0, 120, 10, 1, 0, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
UPDATE storage_buckets SET used_bytes = 100 WHERE id = 'bkt_default'`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO invites(code, created_by, used_by, created_at, expires_at, max_uses, use_count)
VALUES
  ('inv_consumed', 'usr_del', 'usr_del', ?, ?, 1, 1),
  ('inv_unlimited', 'usr_del', NULL, ?, NULL, 0, 0),
  ('inv_keep', 'usr_keep', 'usr_keep', ?, NULL, 3, 1)`,
		now, now+3600, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `
INSERT INTO audit_logs(id, actor_id, action, target, ip, meta, created_at)
VALUES
  ('aud_del', 'usr_del', 'image.upload', 'img_1', '127.0.0.1', '{"k":"v"}', ?),
  ('aud_keep', 'usr_keep', 'user.login', 'usr_keep', '127.0.0.2', '', ?),
  ('aud_null', NULL, 'system.boot', '', '', '', ?)`,
		now, now, now); err != nil {
		t.Fatal(err)
	}
	// Seed active images (plus a soft-deleted tombstone for usr_del) matching:
	// bkt_custom: 80 (usr_del) + 40 (usr_keep) = 120
	// bkt_default: 70 (usr_del, legacy '') + 30 (usr_keep) = 100
	// Tombstone: 500 (usr_del, bkt_default) - already released, must NOT be deducted.
	if _, err := raw.ExecContext(ctx, `
INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at, deleted_at)
VALUES
  ('img_del_custom', 'usr_del', 'bkt_custom', 'i/2026/11/dc.png', 'dc.png', 'image/png', 80, 1, 1, 'sha-dc', 'public', ?, NULL),
  ('img_del_default', 'usr_del', NULL, 'i/2026/11/dd.png', 'dd.png', 'image/png', 70, 1, 1, 'sha-dd', 'public', ?, NULL),
  ('img_del_tomb', 'usr_del', 'bkt_default', 'i/2026/11/dt.png', 'dt.png', 'image/png', 500, 1, 1, 'sha-dt', 'public', ?, 1),
  ('img_keep_custom', 'usr_keep', 'bkt_custom', 'i/2026/11/kc.png', 'kc.png', 'image/png', 40, 1, 1, 'sha-kc', 'public', ?, NULL),
  ('img_keep_default', 'usr_keep', 'bkt_default', 'i/2026/11/kd.png', 'kd.png', 'image/png', 30, 1, 1, 'sha-kd', 'public', ?, NULL)`,
		now, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	// Pre-v11 deletion must fail due to invites/audit_logs FKs without ON DELETE SET NULL.
	if _, err := raw.ExecContext(ctx, `DELETE FROM users WHERE id = 'usr_del'`); err == nil {
		t.Fatal("expected pre-v11 DELETE FROM users to fail on FK constraint")
	}
	raw.Close()

	database, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade v10->v11: %v", err)
	}
	defer database.Close()

	var version, violations, fkEnabled int
	if err := database.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != 13 {
		t.Fatalf("schema version = %d, err = %v; want 13", version, err)
	}
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil || violations != 0 {
		t.Fatalf("foreign key violations = %d, err = %v", violations, err)
	}
	if err := database.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		t.Fatalf("foreign_keys = %d, err = %v", fkEnabled, err)
	}
	var idxName string
	if err := database.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_audit_created'`).Scan(&idxName); err != nil {
		t.Fatalf("idx_audit_created missing after rebuild: %v", err)
	}
	// Verify CHECK constraints survived invites rebuild.
	if _, err := database.ExecContext(ctx, `INSERT INTO invites(code, created_at, max_uses, use_count) VALUES('bad_max', ?, -1, 0)`, now); err == nil {
		t.Fatal("CHECK(max_uses >= 0) lost on invites rebuild")
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO invites(code, created_at, max_uses, use_count) VALUES('bad_use', ?, 1, -1)`, now); err == nil {
		t.Fatal("CHECK(use_count >= 0) lost on invites rebuild")
	}

	// Verify seeded invites and audit_logs survived intact, and delete usr_del.
	if _, err := database.ExecContext(ctx, `DELETE FROM users WHERE id = 'usr_del'`); err != nil {
		t.Fatalf("v11 DELETE FROM users failed: %v", err)
	}

	var createdBy, usedBy sql.NullString
	var maxUses, useCount int
	var expiresAt sql.NullInt64
	if err := database.QueryRowContext(ctx, `SELECT created_by, used_by, expires_at, max_uses, use_count FROM invites WHERE code = 'inv_consumed'`).
		Scan(&createdBy, &usedBy, &expiresAt, &maxUses, &useCount); err != nil {
		t.Fatal(err)
	}
	if createdBy.Valid || usedBy.Valid || !expiresAt.Valid || maxUses != 1 || useCount != 1 {
		t.Fatalf("inv_consumed = (%+v, %+v, %+v, %d, %d)", createdBy, usedBy, expiresAt, maxUses, useCount)
	}
	if err := database.QueryRowContext(ctx, `SELECT created_by, used_by, max_uses, use_count FROM invites WHERE code = 'inv_unlimited'`).
		Scan(&createdBy, &usedBy, &maxUses, &useCount); err != nil {
		t.Fatal(err)
	}
	if createdBy.Valid || usedBy.Valid || maxUses != 0 || useCount != 0 {
		t.Fatalf("inv_unlimited = (%+v, %+v, %d, %d)", createdBy, usedBy, maxUses, useCount)
	}
	if err := database.QueryRowContext(ctx, `SELECT created_by, used_by FROM invites WHERE code = 'inv_keep'`).
		Scan(&createdBy, &usedBy); err != nil {
		t.Fatal(err)
	}
	if !createdBy.Valid || createdBy.String != "usr_keep" || !usedBy.Valid || usedBy.String != "usr_keep" {
		t.Fatalf("inv_keep altered = (%+v, %+v)", createdBy, usedBy)
	}

	var actorID sql.NullString
	var action, target, ip, meta string
	if err := database.QueryRowContext(ctx, `SELECT actor_id, action, target, ip, meta FROM audit_logs WHERE id = 'aud_del'`).
		Scan(&actorID, &action, &target, &ip, &meta); err != nil {
		t.Fatal(err)
	}
	if actorID.Valid || action != "image.upload" || target != "img_1" || ip != "127.0.0.1" || meta != `{"k":"v"}` {
		t.Fatalf("aud_del = (%+v, %q, %q, %q, %q)", actorID, action, target, ip, meta)
	}
	if err := database.QueryRowContext(ctx, `SELECT actor_id FROM audit_logs WHERE id = 'aud_keep'`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if !actorID.Valid || actorID.String != "usr_keep" {
		t.Fatalf("aud_keep actor_id = %+v", actorID)
	}

	var customUsed, defaultUsed int64
	if err := database.QueryRowContext(ctx, `SELECT used_bytes FROM storage_buckets WHERE id = 'bkt_custom'`).Scan(&customUsed); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `SELECT used_bytes FROM storage_buckets WHERE id = 'bkt_default'`).Scan(&defaultUsed); err != nil {
		t.Fatal(err)
	}
	if customUsed != 40 || defaultUsed != 30 {
		t.Fatalf("bucket used_bytes after user cascade = custom:%d default:%d, want 40/30", customUsed, defaultUsed)
	}
}

func TestOpenUsesImmediateTransactions(t *testing.T) {
	ctx := context.Background()
	memDB, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	memTx, err := memDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf(":memory: BeginTx failed: %v", err)
	}
	if err := memTx.Rollback(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "immediate.db")
	db1, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	db2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	if _, err := db1.ExecContext(ctx, `CREATE TABLE counter (n INTEGER NOT NULL); INSERT INTO counter(n) VALUES (0)`); err != nil {
		t.Fatal(err)
	}

	// db1 acquires the IMMEDIATE write lock before executing any statement in the tx.
	tx1, err := db1.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	// WAL readers and ReadOnly transactions on db2 must still proceed immediately.
	var n int
	if err := db2.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
		tx1.Rollback()
		t.Fatalf("WAL read while writer holds IMMEDIATE lock: %v", err)
	}
	roTx, err := db2.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		tx1.Rollback()
		t.Fatalf("ReadOnly tx while writer holds IMMEDIATE lock: %v", err)
	}
	_ = roTx.Rollback()

	// A second write tx on db2 must block until tx1 commits, rather than failing
	// immediately with SQLITE_BUSY on a deferred read-then-write upgrade.
	released := make(chan struct{})
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = tx1.Commit()
		close(released)
	}()
	tx2, err := db2.BeginTx(ctx, nil)
	if err != nil {
		<-released
		t.Fatalf("db2 BeginTx after waiting for IMMEDIATE lock: %v", err)
	}
	<-released
	_ = tx2.Rollback()

	// Interleave concurrent read-then-write transactions across both pools.
	const workers = 2
	const iters = 15
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)
	for w, pool := range []*sql.DB{db1, db2} {
		wg.Add(1)
		go func(id int, d *sql.DB) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				tx, err := d.BeginTx(ctx, nil)
				if err != nil {
					errs <- fmt.Errorf("worker %d begin: %w", id, err)
					return
				}
				var cur int
				if err := tx.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&cur); err != nil {
					_ = tx.Rollback()
					errs <- fmt.Errorf("worker %d select: %w", id, err)
					return
				}
				time.Sleep(2 * time.Millisecond)
				if _, err := tx.ExecContext(ctx, `UPDATE counter SET n = ?`, cur+1); err != nil {
					_ = tx.Rollback()
					errs <- fmt.Errorf("worker %d update: %w", id, err)
					return
				}
				if err := tx.Commit(); err != nil {
					errs <- fmt.Errorf("worker %d commit: %w", id, err)
					return
				}
			}
		}(w, pool)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := db1.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != workers*iters {
		t.Fatalf("counter = %d, want %d", n, workers*iters)
	}
}

func TestOpenExistingEnforcesPragmasAndRejectsMissingOrMemory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Reject empty, in-memory, invalid URI, non-local host, and missing files.
	missingPlain := filepath.Join(dir, "missing.db")
	missingURI := "file:" + filepath.Join(dir, "missing-uri.db") + "?mode=rwc"
	for _, spec := range []string{
		"",
		":memory:",
		"file::memory:",
		"file::memory:?cache=shared",
		"file:mem?mode=memory",
		"file:mem?mode=MEMORY",
		"file:" + filepath.Join(dir, "bad.db") + "?_pragma=%ZZ",
		"file://example.com/a.db",
		"file:",
		missingPlain,
		missingURI,
	} {
		if got, err := OpenExisting(ctx, spec); err == nil {
			got.Close()
			t.Errorf("OpenExisting(%q) succeeded, want error", spec)
		}
	}
	for _, p := range []string{missingPlain, filepath.Join(dir, "missing-uri.db")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenExisting created missing file %s: %v", p, err)
		}
	}

	// Unmigrated existing DB must stay unmigrated (no schema_migrations created).
	unmigratedPath := filepath.Join(dir, "unmigrated.db")
	raw, err := sql.Open("sqlite", "file:"+unmigratedPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TABLE parents(id INTEGER PRIMARY KEY); CREATE TABLE children(pid INTEGER REFERENCES parents(id));`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()

	// Place a deceptive directory name containing "_pragma=busy_timeout".
	trickyDir := filepath.Join(dir, "_pragma=busy_timeout")
	if err := os.MkdirAll(trickyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	trickyPath := filepath.Join(trickyDir, "test.db")
	seedDB, err := Open(ctx, trickyPath)
	if err != nil {
		t.Fatal(err)
	}
	seedDB.Close()

	checkPragmas := func(spec string, wantMigrated int) {
		t.Helper()
		d, err := OpenExisting(ctx, spec)
		if err != nil {
			t.Fatalf("OpenExisting(%q): %v", spec, err)
		}
		defer d.Close()
		var fk, bt int
		if err := d.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := d.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&bt); err != nil {
			t.Fatal(err)
		}
		if fk != 1 || bt != 5000 {
			t.Fatalf("%q: foreign_keys=%d busy_timeout=%d, want 1/5000", spec, fk, bt)
		}
		var migrated int
		if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&migrated); err != nil {
			t.Fatal(err)
		}
		if migrated != wantMigrated {
			t.Fatalf("%q: schema_migrations count=%d, want %d", spec, migrated, wantMigrated)
		}
	}

	checkPragmas(unmigratedPath, 0)
	checkPragmas((&url.URL{Scheme: "file", Path: unmigratedPath, RawQuery: "foo=_pragma=busy_timeout&_pragma=busy_timeout(0)&_pragma=foreign_keys(0)&_fk=0&_busy_timeout=0&_txlock=deferred"}).String(), 0)
	checkPragmas((&url.URL{Scheme: "file", Path: trickyPath, RawQuery: "_pragma=cache_size(100)&cache=shared"}).String(), 1)

	// Verify foreign keys are truly enforced (rejects orphan child) and cache_size(100) was preserved.
	d, err := OpenExisting(ctx, (&url.URL{Scheme: "file", Path: unmigratedPath, RawQuery: "_pragma=cache_size(100)&_fk=0"}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ExecContext(ctx, `INSERT INTO children(pid) VALUES (999)`); err == nil || !strings.Contains(strings.ToLower(err.Error()), "foreign key") {
		t.Fatalf("expected FK constraint error, got: %v", err)
	}
	var cacheSize int
	if err := d.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		t.Fatal(err)
	}
	if cacheSize != 100 {
		t.Fatalf("cache_size = %d, want 100", cacheSize)
	}
}
