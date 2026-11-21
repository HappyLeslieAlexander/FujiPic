package db

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestDatabaseFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.db")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	database, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
}

func TestDatabaseFileIsPrivateForFileURIs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	t.Run("relative-file-uri", func(t *testing.T) {
		relDir := filepath.Join(base, "relwork")
		if err := os.MkdirAll(relDir, 0o750); err != nil {
			t.Fatal(err)
		}
		t.Chdir(relDir)
		database, err := Open(ctx, "file:nested/rel.db?cache=shared")
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, filepath.Join(relDir, "nested", "rel.db"), true)
	})

	t.Run("relative-plain-path", func(t *testing.T) {
		relDir := filepath.Join(base, "relplain")
		if err := os.MkdirAll(relDir, 0o750); err != nil {
			t.Fatal(err)
		}
		t.Chdir(relDir)
		database, err := Open(ctx, "nested/plain.db")
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, filepath.Join(relDir, "nested", "plain.db"), true)
	})

	t.Run("absolute-single-slash", func(t *testing.T) {
		p := filepath.Join(base, "sub1", "single.db")
		database, err := Open(ctx, "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, p, true)
	})

	t.Run("absolute-triple-slash", func(t *testing.T) {
		p := filepath.Join(base, "sub2", "triple.db")
		database, err := Open(ctx, (&url.URL{Scheme: "file", Path: p}).String())
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, p, true)
	})

	t.Run("localhost-authority", func(t *testing.T) {
		p := filepath.Join(base, "sub3", "local.db")
		database, err := Open(ctx, (&url.URL{Scheme: "file", Host: "localhost", Path: p}).String())
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, p, true)
	})

	t.Run("percent-encoded-special-chars", func(t *testing.T) {
		p := filepath.Join(base, "sub4", "my db #1%?.db")
		uri := "file://" + (&url.URL{Path: p}).EscapedPath() + "?cache=shared"
		database, err := Open(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, p, true)
	})

	t.Run("tightens-existing-permissive-db-and-companions", func(t *testing.T) {
		p := filepath.Join(base, "sub5", "existing.db")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{p, p + "-wal", p + "-shm"} {
			if err := os.WriteFile(f, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		database, err := Open(ctx, "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		assertPrivateDBFiles(t, p, false)
	})

	t.Run("in-memory-uris-do-not-create-files", func(t *testing.T) {
		memDir := filepath.Join(base, "memcheck")
		if err := os.MkdirAll(memDir, 0o750); err != nil {
			t.Fatal(err)
		}
		t.Chdir(memDir)
		for _, spec := range []string{":memory:", "file::memory:", "file:mem.db?mode=memory"} {
			database, err := Open(ctx, spec)
			if err != nil {
				t.Fatalf("Open(%q): %v", spec, err)
			}
			database.Close()
		}
		entries, err := os.ReadDir(memDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("in-memory Open created files: %+v", entries)
		}
	})
}

func assertPrivateDBFiles(t *testing.T, path string, checkNewDir bool) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %04o, want 0600", path, info.Mode().Perm())
	}
	if checkNewDir {
		dirInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatalf("stat dir %s: %v", filepath.Dir(path), err)
		}
		if dirInfo.Mode().Perm()&0o027 != 0 {
			t.Fatalf("dir %s mode = %04o, want no group-write or world access", filepath.Dir(path), dirInfo.Mode().Perm())
		}
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := path + suffix
		sInfo, err := os.Stat(sidecar)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("stat %s: %v", sidecar, err)
		}
		if sInfo.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", sidecar, sInfo.Mode().Perm())
		}
	}
}
