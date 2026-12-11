package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"fujipic/internal/db"
	"fujipic/internal/model"
)

func TestDeletedReplayDoesNotRecreatePurges(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	first, err := s.SoftDeleteImageWithPurge(ctx, img.UserID, img.ID, "https://img.test")
	if err != nil || first.AlreadyDeleted {
		t.Fatal(first, err)
	}
	if _, err := s.db.Exec(`DELETE FROM cdn_purges`); err != nil {
		t.Fatal(err)
	}
	again, err := s.SoftDeleteImageWithPurge(ctx, img.UserID, img.ID, "https://img.test")
	if err != nil || !again.AlreadyDeleted {
		t.Fatal(again, err)
	}
	purges, err := s.PendingCDNPurges(ctx, 10)
	if err != nil || len(purges) != 0 {
		t.Fatal(purges, err)
	}
}

func TestRetentionPreservesCleanupObligations(t *testing.T) {
	s, img := mediaFixture(t)
	ctx := context.Background()
	if _, err := s.SoftDeleteImageWithPurge(ctx, img.UserID, img.ID, "https://img.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE images SET deleted_at=1`); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM images`).Scan(&count); err != nil || count != want {
			t.Fatal(count, err)
		}
	}
	check(1)
	if _, err := s.db.Exec(`DELETE FROM pending_deletes`); err != nil {
		t.Fatal(err)
	}
	check(1)
	if _, err := s.db.Exec(`DELETE FROM cdn_purges`); err != nil {
		t.Fatal(err)
	}
	check(0)
	pending, err := s.PendingDeletes(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatal("pruning requeued objects", pending, err)
	}
}

func TestBusyPreviewDoesNotSpendAttempt(t *testing.T) {
	s, _ := mediaFixture(t)
	ctx := context.Background()
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeferPreview(ctx, *j); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := s.db.QueryRow(`SELECT attempts FROM media_jobs`).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatal(attempts, err)
	}
	if _, err := s.ClaimMedia(ctx); err != ErrNotFound {
		t.Fatal("busy-loop retry", err)
	}
}

func TestPruneHistoryCDNPurgeCorrelation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u := newUser(t, s, "prune-corr@example.test", "user")
	if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
		ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
	}); err != nil {
		t.Fatal(err)
	}

	insertDeleted := func(id, key, mime string) {
		t.Helper()
		img := &model.Image{
			ID: id, UserID: u.ID, BucketID: model.DefaultBucketID,
			ObjectKey: key, OriginalName: id + ".bin", MIME: mime,
			SizeBytes: 10, Width: 1, Height: 1, SHA256: "sha-" + id,
			Visibility: "public", CreatedAt: 1,
		}
		if err := s.InsertImage(ctx, img); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM media_jobs WHERE image_id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE images SET deleted_at=1 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Unrelated purges and LIKE-wildcard lookalikes (_, %) must NOT block pruning.
	insertDeleted("img_under", "a.png", "image/png")
	insertDeleted("img_pct", "x%y.png", "image/png")
	insertDeleted("img_sub", "2026/a.png", "image/png")
	insertDeleted("img_blocked", "i/2026/11/blocked.png", "image/png")
	if err := s.AddCDNPurge(ctx, "https://img.test/foo_a.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCDNPurge(ctx, "https://img.test/xZy.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCDNPurge(ctx, "https://img.test/a.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCDNPurge(ctx, "https://img.test/i/2026/11/blocked.png"); err != nil {
		t.Fatal(err)
	}

	// img_under ("a.png") matches https://img.test/a.png by suffix; img_pct ("x%y.png")
	// and img_sub ("2026/a.png") must be pruned immediately despite active purges.
	if err := s.PruneHistory(ctx); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		t.Helper()
		var c int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM images WHERE id=?`, id).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c > 0
	}
	if exists("img_pct") {
		t.Fatal("img_pct blocked by literal '%' lookalike purge")
	}
	if exists("img_sub") {
		t.Fatal("img_sub ('2026/a.png') blocked by shorter '/a.png' purge")
	}
	if !exists("img_under") || !exists("img_blocked") {
		t.Fatal("images with matching pending cdn_purges were pruned prematurely")
	}

	// Removing https://img.test/a.png unblocks img_under even while foo_a.png & blocked.png remain.
	if err := s.DeleteCDNPurge(ctx, "https://img.test/a.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if exists("img_under") {
		t.Fatal("img_under blocked by 'foo_a.png' ('_' treated as wildcard?) or unrelated purge")
	}
	if !exists("img_blocked") {
		t.Fatal("img_blocked pruned while its purge is still pending")
	}

	// Clear remaining purges and verify img_blocked is pruned.
	if err := s.DeleteCDNPurge(ctx, "https://img.test/i/2026/11/blocked.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCDNPurge(ctx, "https://img.test/foo_a.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCDNPurge(ctx, "https://img.test/xZy.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if exists("img_blocked") {
		t.Fatal("img_blocked not pruned after purge cleared")
	}

	// 2. Derived <stem>-<rand>.preview.png purge blocks tombstone after media_jobs is deleted,
	// even after the original object's purge already succeeded.
	extImg := &model.Image{
		ID: "img_ext_prev", UserID: u.ID, BucketID: model.DefaultBucketID,
		ObjectKey: "i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.svg", OriginalName: "ext.svg",
		MIME: "image/svg+xml", SizeBytes: 25, Width: 10, Height: 10, SHA256: "sha-ext-prev",
		Visibility: "public", CreatedAt: 1,
	}
	if err := s.InsertImage(ctx, extImg); err != nil {
		t.Fatal(err)
	}
	j, err := s.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	previewKey := "i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa-rand123456.preview.png"
	if err := s.ReservePreview(ctx, *j, previewKey, 15); err != nil {
		t.Fatal(err)
	}
	if err := s.CompletePreview(ctx, *j); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SoftDeleteImageWithPurge(ctx, u.ID, extImg.ID, "https://img.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE images SET deleted_at=1 WHERE id=?`, extImg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM pending_deletes`); err != nil {
		t.Fatal(err)
	}
	// Simulate original purge completing while preview purge is still pending.
	if err := s.DeleteCDNPurge(ctx, "https://img.test/"+extImg.ObjectKey); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(extImg.ID) {
		t.Fatal("tombstone pruned while derived .preview.png purge was still pending")
	}
	// An unrelated nested path or unrelated image purge must not keep extImg alive once preview purge clears.
	if err := s.DeleteCDNPurge(ctx, "https://img.test/"+previewKey); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCDNPurge(ctx, "https://img.test/i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa-sub/x.preview.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(extImg.ID) {
		t.Fatal("tombstone not pruned after preview purge cleared")
	}
}

func TestPruneHistoryMultiDotEndToEndAndBoundaryCases(t *testing.T) {
	t.Run("end_to_end_multi_dot_soft_delete_and_prune", func(t *testing.T) {
		s := newTestStore(t)
		ctx := context.Background()
		u := newUser(t, s, "e2e-multidot@example.test", "user")
		if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
			ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
		}); err != nil {
			t.Fatal(err)
		}
		img := &model.Image{
			ID: "img_e2e_multidot", UserID: u.ID, BucketID: model.DefaultBucketID,
			ObjectKey: "i/2026/11/abc.v1.raw", OriginalName: "abc.v1.raw",
			MIME: "application/x-camera-raw", SizeBytes: 100, Width: 10, Height: 10,
			SHA256: "sha-e2e-multidot", Visibility: "public", CreatedAt: 1,
		}
		if err := s.InsertImage(ctx, img); err != nil {
			t.Fatal(err)
		}
		j, err := s.ClaimMedia(ctx)
		if err != nil {
			t.Fatal(err)
		}
		previewKey := "i/2026/11/abc.v1-0123456789abcdef.preview.png"
		if err := s.ReservePreview(ctx, *j, previewKey, 25); err != nil {
			t.Fatal(err)
		}
		if err := s.CompletePreview(ctx, *j); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SoftDeleteImageWithPurge(ctx, u.ID, img.ID, "https://img.test"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE images SET deleted_at=1 WHERE id=?`, img.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM pending_deletes`); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteCDNPurge(ctx, "https://img.test/"+img.ObjectKey); err != nil {
			t.Fatal(err)
		}
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE id=?`, img.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("multi-dot image %q prematurely pruned while preview purge %q was still pending", img.ObjectKey, previewKey)
		}
		if err := s.DeleteCDNPurge(ctx, "https://img.test/"+previewKey); err != nil {
			t.Fatal(err)
		}
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE id=?`, img.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("multi-dot image %q not pruned after preview purge cleared (count=%d)", img.ObjectKey, count)
		}
	})

	cases := []struct {
		name     string
		key      string
		purgeURL string
		wantKept bool
	}{
		{
			name:     "scheme_host_preview_does_not_match",
			key:      "a.png",
			purgeURL: "https://a-b.preview.png",
			wantKept: false,
		},
		{
			name:     "scheme_host_exact_key_does_not_match",
			key:      "a.png",
			purgeURL: "https://a.png",
			wantKept: false,
		},
		{
			name:     "scheme_host_a_dash_still_matches_real_path_preview",
			key:      "a.png",
			purgeURL: "https://a-cdn.test/a-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "root_key_matches_nested_base_path_preview",
			key:      "a.png",
			purgeURL: "https://cdn.test/a-b/a-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "multi_dot_key_matches_full_stem_preview",
			key:      "i/2026/11/abc.v1.raw",
			purgeURL: "https://img.test/i/2026/11/abc.v1-rand123456.preview.png",
			wantKept: true,
		},
		{
			name:     "multi_dot_key_matches_with_cdn_path_prefix",
			key:      "i/2026/11/abc.v1.raw",
			purgeURL: "https://cdn.test/prefix/i/2026/11/abc.v1-rand123456.preview.png",
			wantKept: true,
		},
		{
			name:     "multi_dot_key_does_not_match_first_dot_stem_preview",
			key:      "i/2026/11/abc.v1.raw",
			purgeURL: "https://img.test/i/2026/11/abc-other12345.preview.png",
			wantKept: false,
		},
		{
			name:     "multi_dot_key_respects_directory_boundary",
			key:      "i/2026/11/abc.v1.raw",
			purgeURL: "https://img.test/xi/2026/11/abc.v1-rand123456.preview.png",
			wantKept: false,
		},
		{
			name:     "dot_in_directory_matches_preview",
			key:      "v1.0/abc.raw",
			purgeURL: "https://img.test/v1.0/abc-rand123456.preview.png",
			wantKept: true,
		},
		{
			name:     "dot_in_directory_with_dotless_basename_matches_preview",
			key:      "v1.0/nodot",
			purgeURL: "https://img.test/v1.0/nodot-rand123456.preview.png",
			wantKept: true,
		},
		{
			name:     "dotless_key_matches_preview",
			key:      "i/2026/11/nodot",
			purgeURL: "https://img.test/i/2026/11/nodot-rand123456.preview.png",
			wantKept: true,
		},
		{
			name:     "dotless_key_rejects_empty_rand_preview",
			key:      "i/2026/11/nodot",
			purgeURL: "https://img.test/i/2026/11/nodot-.preview.png",
			wantKept: false,
		},
		{
			name:     "subdir_key_does_not_match_deeper_subdir_preview",
			key:      "2026/a.png",
			purgeURL: "https://img.test/2026/a-sub/a-rand123.preview.png",
			wantKept: false,
		},
		{
			name:     "like_wildcards_in_preview_stem_not_treated_as_wildcards",
			key:      "i/2026/11/a_b%c.png",
			purgeURL: "https://img.test/i/2026/11/aXbYc-rand123.preview.png",
			wantKept: false,
		},
		{
			name:     "like_wildcards_in_preview_stem_match_literal",
			key:      "i/2026/11/a_b%c.png",
			purgeURL: "https://img.test/i/2026/11/a_b%c-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "hyphenated_multi_dot_stem_matches_preview",
			key:      "i/2026/11/my-img.v1.raw",
			purgeURL: "https://img.test/i/2026/11/my-img.v1-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "hyphenated_multi_dot_stem_rejects_sibling_prefix",
			key:      "i/2026/11/my-img.v1.raw",
			purgeURL: "https://img.test/i/2026/11/my-other-rand123.preview.png",
			wantKept: false,
		},
		{
			name:     "leading_hyphen_stem_matches_preview",
			key:      "i/2026/11/-lead.raw",
			purgeURL: "https://img.test/i/2026/11/-lead-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "trailing_dot_stem_matches_preview",
			key:      "i/2026/11/abc.",
			purgeURL: "https://img.test/i/2026/11/abc-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "trailing_dot_stem_rejects_dot_dash_preview",
			key:      "i/2026/11/abc.",
			purgeURL: "https://img.test/i/2026/11/abc.-rand123.preview.png",
			wantKept: false,
		},
		{
			name:     "leading_dot_hidden_file_matches_preview",
			key:      "i/2026/11/.hidden",
			purgeURL: "https://img.test/i/2026/11/.hidden-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "utf8_multibyte_multi_dot_matches_preview",
			key:      "i/2026/11/图片.v1.raw",
			purgeURL: "https://img.test/i/2026/11/图片.v1-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "utf8_multibyte_multi_dot_rejects_wrong_stem",
			key:      "i/2026/11/图片.v1.raw",
			purgeURL: "https://img.test/i/2026/11/图片-rand123.preview.png",
			wantKept: false,
		},
		{
			name:     "nested_scheme_in_proxy_path_matches_preview",
			key:      "i/2026/11/a.raw",
			purgeURL: "https://proxy.test/https://img.test/i/2026/11/a-rand123.preview.png",
			wantKept: true,
		},
		{
			name:     "malformed_empty_and_authority_only_urls_do_not_match",
			key:      "a.png",
			purgeURL: "https://img.test/.preview.png",
			wantKept: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := context.Background()
			u := newUser(t, s, "case-"+tc.name+"@example.test", "user")
			if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
				ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
			}); err != nil {
				t.Fatal(err)
			}
			img := &model.Image{
				ID: "img_case", UserID: u.ID, BucketID: model.DefaultBucketID,
				ObjectKey: tc.key, OriginalName: "file.bin", MIME: "application/octet-stream",
				SizeBytes: 10, Width: 1, Height: 1, SHA256: "sha-case",
				Visibility: "public", CreatedAt: 1,
			}
			if err := s.InsertImage(ctx, img); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `DELETE FROM media_jobs WHERE image_id=?`, img.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE images SET deleted_at=1 WHERE id=?`, img.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.AddCDNPurge(ctx, tc.purgeURL); err != nil {
				t.Fatal(err)
			}
			if err := s.PruneHistory(ctx); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE id=?`, img.ID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			gotKept := count > 0
			if gotKept != tc.wantKept {
				t.Fatalf("case %s (key=%q, purgeURL=%q): gotKept=%v, wantKept=%v",
					tc.name, tc.key, tc.purgeURL, gotKept, tc.wantKept)
			}
		})
	}

	t.Run("unrelated_poison_purge_does_not_block_500_plus_tombstones", func(t *testing.T) {
		s := newTestStore(t)
		ctx := context.Background()
		u := newUser(t, s, "poison-500@example.test", "user")
		if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
			ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
		}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 520; i++ {
			id := fmt.Sprintf("img_poison_%03d", i)
			img := &model.Image{
				ID: id, UserID: u.ID, BucketID: model.DefaultBucketID,
				ObjectKey: fmt.Sprintf("i/2026/11/%s.png", id), OriginalName: id + ".png",
				MIME: "image/png", SizeBytes: 10, Width: 1, Height: 1, SHA256: "sha-" + id,
				Visibility: "public", CreatedAt: 1,
			}
			if err := s.InsertImage(ctx, img); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE images SET deleted_at=1`); err != nil {
			t.Fatal(err)
		}
		if err := s.AddCDNPurge(ctx, "https://img.test/i/2026/11/unrelated-poison.png"); err != nil {
			t.Fatal(err)
		}
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 20 {
			t.Fatalf("expected 500 of 520 tombstones pruned on first sweep, got remaining=%d", count)
		}
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected remaining 20 tombstones pruned on second sweep, got remaining=%d", count)
		}
	})

	t.Run("blocked_tombstones_beyond_500_do_not_hide_unblocked_tombstones", func(t *testing.T) {
		s := newTestStore(t)
		ctx := context.Background()
		u := newUser(t, s, "blocked-500@example.test", "user")
		if err := s.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
			ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
		}); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for i := 0; i < 510; i++ {
			id := fmt.Sprintf("img_blk_%03d", i)
			key := fmt.Sprintf("i/2026/11/%s.png", id)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at, deleted_at)
				VALUES(?, ?, ?, ?, ?, 'image/png', 10, 1, 1, ?, 'public', 1, 1)`,
				id, u.ID, model.DefaultBucketID, key, id+".png", "sha-"+id); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cdn_purges(url, created_at) VALUES(?, 1)`,
				"https://img.test/"+key); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 15; i++ {
			id := fmt.Sprintf("img_unblk_%02d", i)
			key := fmt.Sprintf("i/2026/11/%s.png", id)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at, deleted_at)
				VALUES(?, ?, ?, ?, ?, 'image/png', 10, 1, 1, ?, 'public', 1, 2)`,
				id, u.ID, model.DefaultBucketID, key, id+".png", "sha-"+id); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := s.PruneHistory(ctx); err != nil {
			t.Fatal(err)
		}
		var blockedCount, unblockedCount int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE id LIKE 'img_blk_%'`).Scan(&blockedCount); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE id LIKE 'img_unblk_%'`).Scan(&unblockedCount); err != nil {
			t.Fatal(err)
		}
		if blockedCount != 510 || unblockedCount != 0 {
			t.Fatalf("blocked=%d (want 510), unblocked=%d (want 0)", blockedCount, unblockedCount)
		}
	})
}

func TestPruneHistoryConcurrentWritersWithLargePreviewPurgeBacklog(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "prune_concurrent.db")

	db1, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	db2, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	s1 := New(db1)
	s2 := New(db2)

	u := newUser(t, s1, "concurrent-prune@example.test", "user")
	if err := s1.EnsureDefaultStorageBucket(ctx, &model.StorageBucket{
		ID: model.DefaultBucketID, Name: "default", Enabled: true, IsDefault: true,
	}); err != nil {
		t.Fatal(err)
	}

	const totalTombstones = 1000
	const totalPreviewPurges = 300
	const activeCount = 20

	tx, err := s1.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	for i := 0; i < totalTombstones; i++ {
		id := fmt.Sprintf("img_tomb_%04d", i)
		key := fmt.Sprintf("i/2026/11/%s.v1.raw", id)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at, deleted_at)
			VALUES(?, ?, ?, ?, ?, 'image/png', 10, 1, 1, ?, 'public', 1, 1)`,
			id, u.ID, model.DefaultBucketID, key, id+".v1.raw", "sha-"+id); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < totalPreviewPurges; i++ {
		url := fmt.Sprintf("https://img.test/i/2026/11/unrelated-%03d-rand123456.preview.png", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO cdn_purges(url, created_at) VALUES(?, 1)`, url); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < activeCount; i++ {
		id := fmt.Sprintf("img_active_%02d", i)
		key := fmt.Sprintf("i/2026/11/%s.png", id)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO images(id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at)
			VALUES(?, ?, ?, ?, ?, 'image/png', 10, 1, 1, ?, 'public', 1)`,
			id, u.ID, model.DefaultBucketID, key, id+".png", "sha-"+id); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	runConcurrentSweep := func(startIdx, endIdx int) {
		t.Helper()
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := s1.PruneHistory(ctx); err != nil {
				errs <- fmt.Errorf("PruneHistory: %w", err)
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := startIdx; i < endIdx; i++ {
				id := fmt.Sprintf("img_active_%02d", i)
				img, err := s2.SoftDeleteImageWithPurge(ctx, u.ID, id, "https://img.test")
				if err != nil {
					errs <- fmt.Errorf("SoftDeleteImageWithPurge(%s): %w", id, err)
					return
				}
				if img.AlreadyDeleted || img.DeletedAt == nil {
					errs <- fmt.Errorf("SoftDeleteImageWithPurge(%s): unexpected state %+v", id, img)
					return
				}
			}
		}()

		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}

	// Sweep 1 concurrently with soft-deleting active images [0..10).
	runConcurrentSweep(0, 10)

	var expiredRemaining, activeRemaining, recentDeleted int
	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at = 1`).Scan(&expiredRemaining); err != nil {
		t.Fatal(err)
	}
	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at IS NULL`).Scan(&activeRemaining); err != nil {
		t.Fatal(err)
	}
	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at > 1`).Scan(&recentDeleted); err != nil {
		t.Fatal(err)
	}
	if expiredRemaining != 500 || activeRemaining != 10 || recentDeleted != 10 {
		t.Fatalf("after sweep 1: expiredRemaining=%d (want 500), activeRemaining=%d (want 10), recentDeleted=%d (want 10)",
			expiredRemaining, activeRemaining, recentDeleted)
	}

	// Sweep 2 concurrently with soft-deleting active images [10..20).
	runConcurrentSweep(10, 20)

	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at = 1`).Scan(&expiredRemaining); err != nil {
		t.Fatal(err)
	}
	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at IS NULL`).Scan(&activeRemaining); err != nil {
		t.Fatal(err)
	}
	if err := s1.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM images WHERE deleted_at > 1`).Scan(&recentDeleted); err != nil {
		t.Fatal(err)
	}
	if expiredRemaining != 0 || activeRemaining != 0 || recentDeleted != 20 {
		t.Fatalf("after sweep 2: expiredRemaining=%d (want 0), activeRemaining=%d (want 0), recentDeleted=%d (want 20)",
			expiredRemaining, activeRemaining, recentDeleted)
	}
}
