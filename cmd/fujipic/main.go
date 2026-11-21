// Command fujipic is the single binary for the FujiPic service.
//
// Usage:
//
//	fujipic serve
//	fujipic backup --out /backup/fujipic.db
//	FUJIPIC_ADMIN_PASSWORD='...' fujipic admin create --email admin@example.com
//	FUJIPIC_ADMIN_PASSWORD='...' fujipic admin reset-password --email admin@example.com
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"fujipic/internal/auth"
	"fujipic/internal/bucket"
	"fujipic/internal/cdn"
	"fujipic/internal/config"
	"fujipic/internal/db"
	"fujipic/internal/id"
	"fujipic/internal/media"
	"fujipic/internal/model"
	"fujipic/internal/server"
	"fujipic/internal/storage"
	"fujipic/internal/store"
	"fujipic/internal/upload"
	"fujipic/internal/worker"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		if err := runServe(); err != nil {
			fmt.Fprintln(os.Stderr, "fujipic:", err)
			os.Exit(1)
		}
	case "backup":
		if err := runBackup(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "fujipic backup:", err)
			os.Exit(1)
		}
	case "admin":
		if err := runAdmin(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "fujipic admin:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println("fujipic 1.0.0")
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Print(`FujiPic - lightweight multi-user image host

Usage:
  fujipic serve                  Start the HTTP server (default)
  fujipic backup --out FILE      Online SQLite backup using VACUUM INTO
  fujipic admin create --email EMAIL [--quota-mb N]
  fujipic admin reset-password --email EMAIL
  # Both commands read the password from FUJIPIC_ADMIN_PASSWORD.
  fujipic version

Configuration is read from environment variables; see .env.example.
`)
}

func runServe() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	database, err := db.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer database.Close()
	st := store.New(database)

	objects, err := newStorage(ctx, cfg)
	if err != nil {
		return err
	}
	buckets, err := bucket.NewRegistry(st, objects, cfg.StorageEncryptionKey, func(ctx context.Context, b model.StorageBucket, secret string) (storage.Store, error) {
		return storage.NewS3(ctx, storage.S3Options{
			Endpoint:        b.Endpoint,
			Region:          b.Region,
			Bucket:          b.Bucket,
			AccessKeyID:     b.AccessKeyID,
			SecretAccessKey: secret,
			ForcePathStyle:  b.ForcePathStyle,
			HTTPClient:      bucket.PublicHTTPClient(),
		})
	}, cfg.IsProduction())
	if err != nil {
		return err
	}
	buckets.SetLogger(log)
	if err := buckets.EnsureDefault(ctx, cfg.S3Endpoint, cfg.S3Region, cfg.S3Bucket, cfg.S3ForcePathStyle); err != nil {
		return err
	}
	if err := st.ReconcileUserUsage(ctx); err != nil {
		return err
	}
	purger := newPurger(cfg)
	var purgeOrigins []string
	if purger.Enabled() {
		purgeOrigins = append([]string{cfg.PublicBaseURL}, cfg.PublicBaseAliases...)
	}
	if err := st.ConfigurePurgeOrigins(ctx, purgeOrigins); err != nil {
		return err
	}

	if err := bootstrapAdmin(ctx, cfg, st, log); err != nil {
		return err
	}
	cleanupTemp(cfg.TmpDir, log)

	uploads := &upload.Service{
		Store:         st,
		Buckets:       buckets,
		PublicBase:    cfg.PublicBaseURL,
		PublicAliases: cfg.PublicBaseAliases,
		DisablePurge:  !purger.Enabled(),
		TmpDir:        cfg.TmpDir,
		MaxBytes:      cfg.MaxUploadBytes,
		MaxPixels:     cfg.MaxImagePixels,
		MaxDim:        cfg.MaxImageDimension,
		Log:           log,
	}
	var mediaWorker *worker.Media
	if cfg.MediaSocket != "" {
		decoder := media.New(cfg.MediaSocket)
		uploads.Inspector = decoder
		mediaWorker = &worker.Media{Store: st, Buckets: buckets, Client: decoder, TempDir: cfg.TmpDir, MaxBytes: cfg.MaxUploadBytes, MaxPixels: cfg.MaxImagePixels, MaxDim: cfg.MaxImageDimension, Log: log}
	}
	srv, err := server.New(cfg, st, buckets, uploads, purger, log)
	if err != nil {
		return err
	}

	maint := &worker.Maintenance{Store: st, Buckets: buckets, Purger: purger, Interval: 30 * time.Second, TempDir: cfg.TmpDir, Log: log}
	var workerWG sync.WaitGroup
	if mediaWorker != nil {
		workerWG.Add(1)
		go func() { defer workerWG.Done(); mediaWorker.Run(ctx) }()
	}
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		maint.Run(ctx)
	}()

	httpServer := newHTTPServer(cfg.ListenAddr, srv.Handler(), log)
	log.Info("fujipic listening", "addr", cfg.ListenAddr, "env", cfg.AppEnv,
		"storage", cfg.StorageDriver, "public_base", cfg.PublicBaseURL)
	return serveAndShutdown(ctx, stop, httpServer, nil, 15*time.Second, &workerWG, log)
}

func newHTTPServer(addr string, handler http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
}

func serveAndShutdown(ctx context.Context, stop context.CancelFunc, httpServer *http.Server, ln net.Listener, shutdownTimeout time.Duration, workerWG *sync.WaitGroup, log *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		var err error
		if ln != nil {
			err = httpServer.Serve(ln)
		} else {
			err = httpServer.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		stop()
		workerWG.Wait()
		return err
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err := httpServer.Shutdown(shutdownCtx)
		if err != nil {
			_ = httpServer.Close()
			workerWG.Wait()
			if errors.Is(err, context.DeadlineExceeded) {
				log.Warn("http server shutdown timed out; forced close", "err", err)
				return nil
			}
			return err
		}
		workerWG.Wait()
		return nil
	}
}

func newStorage(ctx context.Context, cfg *config.Config) (storage.Store, error) {
	switch cfg.StorageDriver {
	case "memory":
		return storage.NewMemory(), nil
	case "s3":
		return storage.NewS3(ctx, storage.S3Options{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKeyID,
			SecretAccessKey: cfg.S3SecretAccessKey,
			ForcePathStyle:  cfg.S3ForcePathStyle,
		})
	default:
		return nil, fmt.Errorf("unsupported storage driver %q", cfg.StorageDriver)
	}
}

func newPurger(cfg *config.Config) cdn.Purger {
	switch cfg.CDNPurgeProvider {
	case "cloudflare":
		return &cdn.Cloudflare{ZoneID: cfg.CDNZoneID, Token: cfg.CDNPurgeToken, Client: cdn.DefaultHTTPClient()}
	case "generic":
		return &cdn.Generic{Endpoint: cfg.CDNPurgeEndpoint, Token: cfg.CDNPurgeToken, Client: cdn.DefaultHTTPClient()}
	default:
		return cdn.None{}
	}
}

func isValidEmail(email string) bool {
	if email == "" || len(email) > 254 || !strings.Contains(email, "@") {
		return false
	}
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email
}

func bootstrapAdmin(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) error {
	bootstrapEmail := store.NormalizeEmail(cfg.BootstrapAdminEmail)
	if bootstrapEmail == "" {
		return nil
	}
	count, err := st.CountUsers(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	if !isValidEmail(bootstrapEmail) {
		return errors.New("BOOTSTRAP_ADMIN_EMAIL must be a valid email address (max 254 bytes)")
	}
	if !auth.ValidPasswordLength(cfg.BootstrapAdminPassword) {
		return errors.New("BOOTSTRAP_ADMIN_PASSWORD must be between 10 and 200 characters")
	}
	hash, err := auth.HashPassword(cfg.BootstrapAdminPassword)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	user := &model.User{
		ID:           id.New("usr"),
		Email:        bootstrapEmail,
		PasswordHash: hash,
		Role:         "admin",
		Status:       "active",
		QuotaBytes:   cfg.DefaultQuotaBytes,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := st.CreateUser(ctx, user); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	log.Info("bootstrap admin created", "email", bootstrapEmail)
	return nil
}

func cleanupTemp(dir string, log *slog.Logger) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("list temp dir", "dir", dir, "err", err)
		}
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "fujipic-upload-") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err == nil {
				log.Info("removed stale temp file", "path", path)
			}
		}
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	out := fs.String("out", "", "output database file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	path := os.Getenv("DATABASE_PATH")
	if path == "" {
		path = "./data/fujipic.db"
	}
	if sameDatabasePath(path, *out) {
		return fmt.Errorf("backup destination %q is the live database", *out)
	}
	ctx := context.Background()
	// Backups must not create or migrate the live database: db.Open would
	// apply pending migrations and would silently create an empty file when
	// DATABASE_PATH points at the wrong location.
	database, err := db.OpenExisting(ctx, path)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
		return err
	}

	// VACUUM INTO refuses to overwrite, and writing straight to the
	// destination would destroy the previous backup if the operation failed.
	// Create a private 0700 temp directory first, write inside it, then
	// rename the backup into place atomically.
	tmpDir, err := os.MkdirTemp(filepath.Dir(*out), ".fujipic-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	tmpPath := filepath.Join(tmpDir, "backup.db")

	oldUmask := syscall.Umask(0o077)
	defer syscall.Umask(oldUmask)
	if _, err := database.ExecContext(ctx, `VACUUM INTO ?`, tmpPath); err != nil {
		return err
	}
	// Backups contain password/token hashes: owner-only access on top of the
	// parent directory's 0750. Static encryption is left to filesystem or
	// backup tooling and documented in README.
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("restrict backup permissions: %w", err)
	}
	if err := os.Rename(tmpPath, *out); err != nil {
		return err
	}
	fmt.Println("backup written to", *out)
	return nil
}

// sameDatabasePath reports whether out refers to the live SQLite database or
// its companion journal/WAL/SHM files. It compares cleaned absolute paths and,
// when both exist, the underlying file identity so hard links and symlinks
// cannot slip through.
func sameDatabasePath(databasePath, out string) bool {
	if strings.HasPrefix(databasePath, "file:") {
		// SQLite decodes percent escapes in file: URIs. Comparing the raw
		// URI would miss the live file when its name contains spaces, '#',
		// '%' or other escaped characters, and permit replacing it.
		u, err := url.Parse(databasePath)
		if err != nil {
			return false // opening the invalid URI will fail before writing
		}
		if strings.EqualFold(u.Query().Get("mode"), "memory") {
			return false
		}
		if u.Opaque != "" {
			// Relative SQLite URIs such as file:data/fujipic.db are opaque
			// URLs to net/url; unlike Path, Opaque is not already unescaped.
			databasePath, err = url.PathUnescape(u.Opaque)
			if err != nil {
				return false
			}
		} else {
			databasePath = u.Path
		}
	} else if i := strings.IndexByte(databasePath, '?'); i >= 0 {
		// Plain DSNs also accept query parameters, but their filesystem
		// path has not gone through URI decoding above.
		databasePath = databasePath[:i]
	}
	if databasePath == "" || databasePath == ":memory:" {
		return false
	}
	normalize := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		p = filepath.Clean(p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		// The file may not exist yet (runBackup checks before opening the
		// database). Resolve the directory so two paths that reach the same
		// not-yet-created file compare equal.
		if resolved, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			return filepath.Join(resolved, filepath.Base(p))
		}
		return p
	}
	dbNorm := normalize(databasePath)
	outNorm := normalize(out)
	outInfo, outErr := os.Stat(out)
	candidates := []string{
		databasePath,
		databasePath + "-wal",
		databasePath + "-shm",
		databasePath + "-journal",
	}
	if dbNorm != "" && dbNorm != databasePath {
		candidates = append(candidates,
			dbNorm+"-wal",
			dbNorm+"-shm",
			dbNorm+"-journal",
		)
	}
	for _, cand := range candidates {
		if normalize(cand) == outNorm {
			return true
		}
		if outErr == nil {
			if candInfo, err := os.Stat(cand); err == nil && os.SameFile(candInfo, outInfo) {
				return true
			}
		}
	}
	return false
}

func runAdmin(args []string) error {
	if len(args) == 0 {
		return errors.New("expected 'create' or 'reset-password'")
	}
	sub := args[0]
	switch sub {
	case "create", "reset-password":
	default:
		return fmt.Errorf("unknown admin subcommand %q", sub)
	}
	fs := flag.NewFlagSet("admin "+sub, flag.ContinueOnError)
	email := fs.String("email", "", "admin email")
	quotaMB := fs.Int64("quota-mb", 1024, "quota in MiB")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	*email = store.NormalizeEmail(*email)
	password := os.Getenv("FUJIPIC_ADMIN_PASSWORD")
	if *email == "" || password == "" {
		return errors.New("--email and FUJIPIC_ADMIN_PASSWORD are required")
	}
	if !isValidEmail(*email) {
		return errors.New("--email must be a valid email address (max 254 bytes)")
	}
	if !auth.ValidPasswordLength(password) {
		return errors.New("FUJIPIC_ADMIN_PASSWORD must be between 10 and 200 characters")
	}
	if sub == "create" && (*quotaMB < 1 || *quotaMB > 1<<20) {
		return errors.New("--quota-mb must be between 1 and 1048576")
	}
	path := os.Getenv("DATABASE_PATH")
	if path == "" {
		path = "./data/fujipic.db"
	}
	ctx := context.Background()
	switch sub {
	case "create":
		database, err := db.Open(ctx, path)
		if err != nil {
			return err
		}
		defer database.Close()
		st := store.New(database)
		if _, err := st.UserByEmail(ctx, *email); err == nil {
			return fmt.Errorf("user %s already exists", *email)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		hash, err := auth.HashPassword(password)
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		user := &model.User{
			ID:           id.New("usr"),
			Email:        *email,
			PasswordHash: hash,
			Role:         "admin",
			Status:       "active",
			QuotaBytes:   *quotaMB << 20,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := st.CreateUser(ctx, user); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("user %s already exists", *email)
			}
			return err
		}
		fmt.Println("admin created:", *email)
		return nil
	case "reset-password":
		database, err := db.OpenExisting(ctx, path)
		if err != nil {
			return err
		}
		defer database.Close()
		st := store.New(database)
		user, err := st.UserByEmail(ctx, *email)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("user %s not found", *email)
		}
		if err != nil {
			return err
		}
		hash, err := auth.HashPassword(password)
		if err != nil {
			return err
		}
		if err := st.UpdatePasswordAndRevokeCredentials(ctx, user.ID, hash, ""); err != nil {
			return err
		}
		fmt.Println("password reset for:", *email)
		return nil
	default:
		return fmt.Errorf("unknown admin subcommand %q", sub)
	}
}
