package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fujipic/internal/auth"
	"fujipic/internal/cdn"
	"fujipic/internal/config"
	"fujipic/internal/db"
	"fujipic/internal/model"
	"fujipic/internal/store"
)

func TestRunBackupRestrictsPermissions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", dbPath)

	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	database.Close()

	out := filepath.Join(dir, "backup", "fujipic.db")
	if err := runBackup([]string{"--out", out}); err != nil {
		t.Fatalf("runBackup: %v", err)
	}

	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("backup permissions = %o, want 0600", perm)
	}
	if info.Size() == 0 {
		t.Fatal("backup file is empty")
	}

	// A second backup must replace the first atomically and keep the mode.
	if err := runBackup([]string{"--out", out}); err != nil {
		t.Fatalf("second runBackup: %v", err)
	}
	info, err = os.Stat(out)
	if err != nil {
		t.Fatalf("stat replaced backup: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("replaced backup permissions = %o, want 0600", perm)
	}
}

func TestRunBackupRejectsLiveDatabasePath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", dbPath)

	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	database.Close()

	for _, out := range []string{dbPath, filepath.Join(dir, "data", "..", "data", "fujipic.db")} {
		if err := runBackup([]string{"--out", out}); err == nil {
			t.Fatalf("runBackup accepted the live database path %q", out)
		}
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("live database was removed: %v", err)
	}
}

func TestRunBackupRejectsLiveDatabaseFileURI(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live database #1%?.db")
	database, err := db.Open(context.Background(), (&url.URL{Scheme: "file", Path: dbPath}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	before, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	uri := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: "cache=shared"}).String()
	// Check the guard before invoking backup so a regression cannot replace
	// an open database, even in this temporary test directory.
	if !sameDatabasePath(uri, dbPath) {
		t.Fatalf("encoded SQLite URI %q was not recognized as %q", uri, dbPath)
	}
	if sameDatabasePath(uri, filepath.Join(dir, "other.db")) {
		t.Fatal("different destination was reported as the live database")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, alternative := range []string{
		"file:" + (&url.URL{Path: dbPath}).EscapedPath() + "?cache=shared",
		(&url.URL{Scheme: "file", Host: "localhost", Path: dbPath}).String(),
		"file:" + (&url.URL{Path: relative}).EscapedPath() + "?cache=shared",
	} {
		if !sameDatabasePath(alternative, dbPath) {
			t.Errorf("SQLite URI %q was not recognized as the live database", alternative)
		}
	}
	t.Setenv("DATABASE_PATH", uri)
	if err := runBackup([]string{"--out", dbPath}); err == nil {
		t.Fatal("backup accepted its live database as output")
	}
	after, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("backup replaced the live database")
	}
	// URI support must still allow backing up to a distinct destination.
	if err := runBackup([]string{"--out", filepath.Join(dir, "backup.db")}); err != nil {
		t.Fatalf("backup of URI database to a distinct destination: %v", err)
	}
}

// TestRunBackupDoesNotCreateOrMigrateDatabase pins that backup is a
// maintenance command: it must refuse a missing DATABASE_PATH instead of
// creating an empty database, and it must not apply pending migrations to an
// existing one.
func TestRunBackupDoesNotCreateOrMigrateDatabase(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", dbPath)
	out := filepath.Join(dir, "backup.db")

	if err := runBackup([]string{"--out", out}); err == nil {
		t.Fatal("runBackup created a missing database")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup created the live database: %v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup wrote output for a missing database: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatal(err)
	}
	database, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TABLE marker(value TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	if err := runBackup([]string{"--out", out}); err != nil {
		t.Fatalf("runBackup on existing database: %v", err)
	}

	for _, path := range []string{dbPath, out} {
		check, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var migrated int
		if err := check.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).
			Scan(&migrated); err != nil {
			check.Close()
			t.Fatal(err)
		}
		check.Close()
		if migrated != 0 {
			t.Fatalf("%s: backup applied migrations", path)
		}
	}
}

func TestSameDatabasePathResolvesSymlinkedParent(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	// The database does not exist yet, so EvalSymlinks fails on the file and
	// the parent directory must be resolved instead.
	dbPath := filepath.Join(real, "fujipic.db")
	if !sameDatabasePath(dbPath, filepath.Join(link, "fujipic.db")) {
		t.Fatal("same file through a symlinked parent was not detected")
	}
	if sameDatabasePath(dbPath, filepath.Join(real, "other.db")) {
		t.Fatal("different files were reported as the same")
	}
}

func TestCleanupTempHandlesGlobMetacharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tmp[1]")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "fujipic-upload-stale")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleanupTemp(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp file was not removed: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file was removed: %v", err)
	}
}

func TestRunAdminRejectsInvalidQuota(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", path)
	t.Setenv("FUJIPIC_ADMIN_PASSWORD", "admin-password-123")

	for _, quota := range []string{"0", "-1", "1048577"} {
		if err := runAdmin([]string{"create", "--email", "admin@example.com", "--quota-mb", quota}); err == nil {
			t.Fatalf("quota %s was accepted", quota)
		}
	}
	if err := runAdmin([]string{"create", "--email", "admin@example.com", "--quota-mb", "1"}); err != nil {
		t.Fatalf("valid quota rejected: %v", err)
	}
}

func TestRunAdminRequiresPasswordEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", path)
	t.Setenv("FUJIPIC_ADMIN_PASSWORD", "")

	if err := runAdmin([]string{"create", "--email", "admin@example.com"}); err == nil {
		t.Fatal("expected missing password error")
	}
	t.Setenv("FUJIPIC_ADMIN_PASSWORD", "admin-password-123")
	if err := runAdmin([]string{"create", "--email", "admin@example.com", "--password", "should-not-be-a-flag"}); err == nil {
		t.Fatal("plaintext --password flag was accepted")
	}
	if err := runAdmin([]string{"create", "--email", "admin@example.com"}); err != nil {
		t.Fatalf("create through environment password: %v", err)
	}
}

func TestRunBackupRequiresOut(t *testing.T) {
	if err := runBackup(nil); err == nil {
		t.Fatal("expected error without --out")
	}
}

func TestBootstrapAdminRequiresStrongPasswordForFirstUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "fujipic.db")
	database, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	st := store.New(database)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		BootstrapAdminEmail:    "admin@example.com",
		BootstrapAdminPassword: "short",
		DefaultQuotaBytes:      1 << 30,
	}

	if err := bootstrapAdmin(context.Background(), cfg, st, logger); err == nil {
		t.Fatal("short bootstrap password was accepted on an empty database")
	}

	cfg.BootstrapAdminPassword = "admin-password-123"
	if err := bootstrapAdmin(context.Background(), cfg, st, logger); err != nil {
		t.Fatalf("valid bootstrap password rejected: %v", err)
	}

	// Existing deployments may still have a legacy short password in the
	// environment; startup must not fail once an admin exists.
	cfg.BootstrapAdminPassword = "short"
	if err := bootstrapAdmin(context.Background(), cfg, st, logger); err != nil {
		t.Fatalf("short password broke startup after bootstrap: %v", err)
	}
}

func TestNewPurgerInjectsNonRedirectingClient(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	cfPurger := newPurger(&config.Config{
		CDNPurgeProvider: "cloudflare",
		CDNZoneID:        "zone123",
		CDNPurgeToken:    "tok",
	})
	cf, ok := cfPurger.(*cdn.Cloudflare)
	if !ok || cf.Client == nil || cf.Client.Timeout != 15*time.Second || cf.Client.CheckRedirect == nil {
		t.Fatalf("unexpected cloudflare purger client: %#v", cfPurger)
	}
	req, _ := http.NewRequest(http.MethodPost, redir.URL, nil)
	resp, err := cf.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || targetHits != 0 {
		t.Fatalf("cloudflare client followed redirect: status=%d targetHits=%d", resp.StatusCode, targetHits)
	}

	genPurger := newPurger(&config.Config{
		CDNPurgeProvider: "generic",
		CDNPurgeEndpoint: redir.URL,
		CDNPurgeToken:    "tok",
	})
	gen, ok := genPurger.(*cdn.Generic)
	if !ok || gen.Client == nil || gen.Client.Timeout != 15*time.Second || gen.Client.CheckRedirect == nil {
		t.Fatalf("unexpected generic purger client: %#v", genPurger)
	}
	if err := gen.Purge(context.Background(), "https://img.example.com/a.png"); err == nil || targetHits != 0 {
		t.Fatalf("generic purger followed redirect or succeeded: err=%v targetHits=%d", err, targetHits)
	}
}

func TestSameDatabasePathAndBackupRejectCompanionFiles(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(realDir, "fujipic.db")
	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Trigger WAL/SHM creation before closing/testing.
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS t(x INT); INSERT INTO t VALUES (1);`); err != nil {
		database.Close()
		t.Fatal(err)
	}
	database.Close()

	// Create symlinked directory and symlinked DB file.
	linkDir := filepath.Join(dir, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	linkDB := filepath.Join(dir, "alias.db")
	if err := os.Symlink(dbPath, linkDB); err != nil {
		t.Fatal(err)
	}

	uri := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: "cache=shared"}).String()
	for _, dsn := range []string{dbPath, uri, linkDB} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			target := dbPath + suffix
			if !sameDatabasePath(dsn, target) {
				t.Errorf("sameDatabasePath(%q, %q) = false, want true", dsn, target)
			}
			viaLinkDir := filepath.Join(linkDir, "fujipic.db"+suffix)
			if !sameDatabasePath(dsn, viaLinkDir) {
				t.Errorf("sameDatabasePath(%q, %q) = false, want true", dsn, viaLinkDir)
			}
		}
	}

	// Hard-link to companion file.
	walPath := dbPath + "-wal"
	if err := os.WriteFile(walPath, []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	hardWal := filepath.Join(dir, "hard-wal")
	if err := os.Link(walPath, hardWal); err == nil {
		if !sameDatabasePath(dbPath, hardWal) {
			t.Errorf("sameDatabasePath(%q, %q) failed to detect hard link to -wal", dbPath, hardWal)
		}
	}

	// Memory URI mode=memory is never treated as a filesystem DB path.
	if sameDatabasePath("file:mem.db?mode=memory", filepath.Join(dir, "mem.db")) {
		t.Fatal("mode=memory URI matched filesystem path")
	}

	// runBackup must refuse writing onto companion files.
	t.Setenv("DATABASE_PATH", dbPath)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := runBackup([]string{"--out", dbPath + suffix}); err == nil {
			t.Fatalf("runBackup accepted companion path %s%s", dbPath, suffix)
		}
	}
	gotWal, err := os.ReadFile(walPath)
	if err != nil || string(gotWal) != "wal" {
		t.Fatalf("companion wal file modified or missing: %q, %v", gotWal, err)
	}
}

func TestRunBackupUsesPrivateTempDir(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "fujipic.db")
	database, err := db.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	database.Close()

	outDir := filepath.Join(dir, "shared")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(outDir, "backup.db")
	t.Setenv("DATABASE_PATH", dbPath)
	if err := runBackup([]string{"--out", out}); err != nil {
		t.Fatalf("runBackup: %v", err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perm = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fujipic-backup-") {
			t.Fatalf("leftover backup temp dir %q", entry.Name())
		}
	}

	// Failure path must also clean up .fujipic-backup-* temp dir.
	t.Setenv("DATABASE_PATH", filepath.Join(dir, "missing.db"))
	if err := runBackup([]string{"--out", out}); err == nil {
		t.Fatal("expected error for missing DB")
	}
	entries, err = os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fujipic-backup-") {
			t.Fatalf("leftover backup temp dir after failure: %q", entry.Name())
		}
	}
}

func TestRunAdminPreValidationAndResetPasswordExistingDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "fujipic.db")
	t.Setenv("DATABASE_PATH", dbPath)
	t.Setenv("FUJIPIC_ADMIN_PASSWORD", "admin-password-123")

	// Unknown subcommand must fail without creating DATABASE_PATH.
	if err := runAdmin([]string{"bogus", "--email", "admin@example.com"}); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown subcommand created DB: %v", err)
	}

	// Invalid emails must fail before DB creation on both create and reset-password.
	overlongEmail := strings.Repeat("a", 243) + "@example.com" // 255 bytes
	for _, sub := range []string{"create", "reset-password"} {
		for _, badEmail := range []string{"not-an-email", "a@b@c", overlongEmail} {
			if err := runAdmin([]string{sub, "--email", badEmail}); err == nil {
				t.Fatalf("%s accepted invalid email %q", sub, badEmail)
			}
			if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s with invalid email created DB: %v", sub, err)
			}
		}
	}

	// reset-password against missing DB must fail without creating DB.
	if err := runAdmin([]string{"reset-password", "--email", "admin@example.com"}); err == nil {
		t.Fatal("reset-password succeeded on missing DB")
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reset-password created missing DB: %v", err)
	}

	// Create user with display-name / mixed-case email, verify normalization.
	if err := runAdmin([]string{"create", "--email", "  Admin <Admin@Example.com>  "}); err != nil {
		t.Fatalf("admin create: %v", err)
	}

	// reset-password on non-existent user returns not found.
	if err := runAdmin([]string{"reset-password", "--email", "missing@example.com"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("reset-password missing user = %v, want not found", err)
	}

	// Info #4 exclusion: reset-password still accepts --quota-mb flag on FlagSet.
	// Seed a session and API token to confirm revocation on reset-password.
	database, err := db.OpenExisting(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(database)
	user, err := st.UserByEmail(context.Background(), "admin@example.com")
	if err != nil {
		database.Close()
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := st.CreateSession(context.Background(), &model.Session{
		ID: "ses_1", UserID: user.ID, TokenHash: "seshash", ExpiresAt: now + 3600, CreatedAt: now,
	}); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := st.CreateToken(context.Background(), &model.APIToken{
		ID: "tok_1", UserID: user.ID, Name: "cli", TokenHash: "tokhash", TokenPrefix: "fjp_123456", Scopes: "upload", CreatedAt: now,
	}); err != nil {
		database.Close()
		t.Fatal(err)
	}
	database.Close()

	t.Setenv("FUJIPIC_ADMIN_PASSWORD", "new-admin-password-456")
	if err := runAdmin([]string{"reset-password", "--email", "ADMIN@EXAMPLE.COM", "--quota-mb", "10"}); err != nil {
		t.Fatalf("admin reset-password: %v", err)
	}

	database, err = db.OpenExisting(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st = store.New(database)
	updated, err := st.UserByEmail(context.Background(), "admin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := auth.VerifyPassword("new-admin-password-456", updated.PasswordHash); err != nil || !ok {
		t.Fatalf("new password verify = %v, %v", ok, err)
	}
	if ok, err := auth.VerifyPassword("admin-password-123", updated.PasswordHash); err != nil || ok {
		t.Fatalf("old password still verifies = %v, %v", ok, err)
	}
	if _, _, err := st.SessionUser(context.Background(), "seshash"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session not revoked after reset-password: %v", err)
	}
	if _, _, err := st.TokenUser(context.Background(), "tokhash"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("API token not revoked after reset-password: %v", err)
	}
}

func TestBootstrapAdminValidatesEmail(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, badEmail := range []string{"bad-email", strings.Repeat("a", 243) + "@example.com"} {
		path := filepath.Join(t.TempDir(), "fujipic.db")
		database, err := db.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		st := store.New(database)
		cfg := &config.Config{
			BootstrapAdminEmail:    badEmail,
			BootstrapAdminPassword: "admin-password-123",
			DefaultQuotaBytes:      1 << 30,
		}
		if err := bootstrapAdmin(context.Background(), cfg, st, logger); err == nil {
			database.Close()
			t.Fatalf("bootstrapAdmin accepted invalid email %q", badEmail)
		}
		count, err := st.CountUsers(context.Background())
		database.Close()
		if err != nil || count != 0 {
			t.Fatalf("unexpected user count %d (err=%v)", count, err)
		}
	}

	path := filepath.Join(t.TempDir(), "fujipic.db")
	database, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st := store.New(database)
	cfg := &config.Config{
		BootstrapAdminEmail:    "  Admin <Admin@Example.com>  ",
		BootstrapAdminPassword: "admin-password-123",
		DefaultQuotaBytes:      1 << 30,
	}
	if err := bootstrapAdmin(context.Background(), cfg, st, logger); err != nil {
		t.Fatalf("valid normalizable bootstrap email rejected: %v", err)
	}
	user, err := st.UserByEmail(context.Background(), "admin@example.com")
	if err != nil || user.Email != "admin@example.com" {
		t.Fatalf("normalized admin lookup = %v, %v", user, err)
	}

	// Once count > 0, invalid BOOTSTRAP_ADMIN_EMAIL must not fail startup.
	cfg.BootstrapAdminEmail = "bad-email"
	if err := bootstrapAdmin(context.Background(), cfg, st, logger); err != nil {
		t.Fatalf("invalid bootstrap email broke startup after user exists: %v", err)
	}
}

func TestHTTPServerErrorLogAndGracefulShutdownTimeout(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := newHTTPServer("127.0.0.1:0", http.NotFoundHandler(), log)
	if srv.ErrorLog == nil {
		t.Fatal("ErrorLog is nil")
	}
	srv.ErrorLog.Println("test error")
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("ErrorLog did not emit JSON: %v (%s)", err, buf.String())
	}
	if entry["level"] != "ERROR" || entry["msg"] != "test error" {
		t.Fatalf("ErrorLog entry = %#v", entry)
	}

	// Signal-triggered shutdown timeout forces close, waits for workers, and returns nil.
	buf.Reset()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	blockedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	timeoutSrv := newHTTPServer(ln.Addr().String(), blockedHandler, log)
	ctx, stop := context.WithCancel(context.Background())
	var workerWG sync.WaitGroup
	workerDone := false
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		workerDone = true
	}()

	reqDone := make(chan error, 1)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveAndShutdown(ctx, stop, timeoutSrv, ln, 30*time.Millisecond, &workerWG, log)
	}()
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err == nil {
			resp.Body.Close()
		}
		reqDone <- err
	}()
	<-started
	stop()
	if err := <-serveErr; err != nil {
		t.Fatalf("serveAndShutdown on timeout = %v, want nil", err)
	}
	if !workerDone {
		t.Fatal("serveAndShutdown returned before workerWG finished")
	}
	if !strings.Contains(buf.String(), "shutdown timed out") {
		t.Fatalf("expected timeout warning log, got %s", buf.String())
	}
	<-reqDone

	// Idle clean shutdown returns nil.
	lnIdle, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	idleCtx, idleStop := context.WithCancel(context.Background())
	idleStop()
	var idleWG sync.WaitGroup
	if err := serveAndShutdown(idleCtx, idleStop, newHTTPServer(lnIdle.Addr().String(), http.NotFoundHandler(), log), lnIdle, time.Second, &idleWG, log); err != nil {
		t.Fatalf("idle serveAndShutdown = %v, want nil", err)
	}

	// Listen/Serve error on closed listener returns non-nil error.
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lnClosed.Close()
	errCtx, errStop := context.WithCancel(context.Background())
	defer errStop()
	var errWG sync.WaitGroup
	if err := serveAndShutdown(errCtx, errStop, newHTTPServer(lnClosed.Addr().String(), http.NotFoundHandler(), log), lnClosed, time.Second, &errWG, log); err == nil {
		t.Fatal("expected error for closed listener")
	}
}
