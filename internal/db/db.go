// Package db opens the SQLite database and applies embedded migrations.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"fujipic/migrations"
)

// Open opens (and creates if needed) the SQLite database, enables WAL and
// foreign keys, then applies any pending migrations.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	target, err := parseSQLiteTarget(path)
	if err != nil {
		return nil, err
	}
	if !target.inMemory && target.fsPath != "" {
		if err := ensurePrivateDatabaseFile(target.fsPath); err != nil {
			return nil, err
		}
	}
	dsn := buildSQLiteDSN(target, true, false)
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(1) // SQLite has a single writer; keep it simple and predictable.
	database.SetConnMaxLifetime(0)
	if err := database.PingContext(ctx); err != nil {
		database.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if err := Migrate(ctx, database); err != nil {
		database.Close()
		return nil, err
	}
	if !target.inMemory && target.fsPath != "" {
		if err := restrictDatabasePermissions(target.fsPath); err != nil {
			database.Close()
			return nil, err
		}
	}
	return database, nil
}

// OpenExisting opens an SQLite database that must already exist. Unlike Open,
// it never creates the file and never applies migrations, so maintenance
// commands such as backup cannot mutate the live database. The connection is
// read/write because reading a WAL database requires access to its shared
// memory file, but no schema changes are performed.
func OpenExisting(ctx context.Context, path string) (*sql.DB, error) {
	target, err := parseSQLiteTarget(path)
	if err != nil {
		return nil, err
	}
	if target.inMemory {
		return nil, fmt.Errorf("database path is in-memory")
	}
	if target.fsPath == "" {
		return nil, fmt.Errorf("database path is empty")
	}
	dsn := buildSQLiteDSN(target, false, true)
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(1)
	database.SetConnMaxLifetime(0)
	if err := database.PingContext(ctx); err != nil {
		database.Close()
		return nil, fmt.Errorf("open existing sqlite database: %w", err)
	}
	return database, nil
}

type sqliteTarget struct {
	uri      *url.URL
	query    url.Values
	fsPath   string
	inMemory bool
}

func parseSQLiteTarget(raw string) (*sqliteTarget, error) {
	if raw == "" {
		return nil, fmt.Errorf("database path is empty")
	}
	if raw == ":memory:" {
		return &sqliteTarget{
			uri:      &url.URL{Scheme: "file", Opaque: ":memory:"},
			query:    url.Values{},
			inMemory: true,
		}, nil
	}
	if !strings.HasPrefix(raw, "file:") {
		u := &url.URL{Scheme: "file"}
		if strings.HasPrefix(raw, "/") {
			u.Path = raw
		} else {
			// Relative paths must use Opaque; Path without a leading slash serializes as "file://rel".
			u.Opaque = (&url.URL{Path: raw}).EscapedPath()
		}
		return &sqliteTarget{
			uri:    u,
			query:  url.Values{},
			fsPath: raw,
		}, nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse database uri: %w", err)
	}
	if u.User != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) {
		return nil, fmt.Errorf("unsupported database uri authority")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("parse database uri query: %w", err)
	}

	var fsPath string
	var inMemory bool
	if u.Opaque != "" {
		unescaped, err := url.PathUnescape(u.Opaque)
		if err != nil {
			return nil, fmt.Errorf("parse database uri path: %w", err)
		}
		if unescaped == ":memory:" {
			inMemory = true
		} else {
			fsPath = unescaped
		}
	} else {
		fsPath = u.Path
	}
	if strings.EqualFold(query.Get("mode"), "memory") {
		inMemory = true
		fsPath = ""
	}
	return &sqliteTarget{
		uri:      u,
		query:    query,
		fsPath:   fsPath,
		inMemory: inMemory,
	}, nil
}

// buildSQLiteDSN enforces connection-level SQLite invariants on the parsed URI
// so every replacement pool connection inherits them and caller query values
// cannot disable busy_timeout, foreign_keys, WAL (when requested), or _txlock.
func buildSQLiteDSN(target *sqliteTarget, wal bool, modeRW bool) string {
	q := make(url.Values, len(target.query)+4)
	for k, vals := range target.query {
		q[k] = append([]string(nil), vals...)
	}
	if modeRW {
		q.Set("mode", "rw")
	}
	q.Set("_txlock", "immediate")
	q.Del("_busy_timeout")
	q.Del("_timeout")
	q.Del("_foreign_keys")
	q.Del("_fk")
	if wal {
		q.Del("_journal_mode")
		q.Del("_journal")
	}

	pragmas := make([]string, 0, len(q["_pragma"])+3)
	for _, p := range q["_pragma"] {
		if isSQLitePragma(p, "busy_timeout") || isSQLitePragma(p, "foreign_keys") || (wal && isSQLitePragma(p, "journal_mode")) {
			continue
		}
		pragmas = append(pragmas, p)
	}
	pragmas = append(pragmas, "busy_timeout(5000)")
	if wal {
		pragmas = append(pragmas, "journal_mode(WAL)")
	}
	pragmas = append(pragmas, "foreign_keys(1)")
	q["_pragma"] = pragmas

	u := *target.uri
	u.RawQuery = q.Encode()
	return u.String()
}

func isSQLitePragma(raw, name string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == name {
		return true
	}
	if !strings.HasPrefix(trimmed, name) || len(trimmed) <= len(name) {
		return false
	}
	switch trimmed[len(name)] {
	case '(', '=', ' ', '\t':
		return true
	default:
		return false
	}
}

func ensurePrivateDatabaseFile(fsPath string) error {
	if err := os.MkdirAll(filepath.Dir(fsPath), 0o750); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	file, err := os.OpenFile(fsPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create private database: %w", err)
	}
	err = file.Chmod(0o600)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func restrictDatabasePermissions(fsPath string) error {
	for _, p := range []string{fsPath, fsPath + "-wal", fsPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("restrict database file permissions: %w", err)
		}
	}
	return nil
}

// Migrate applies every embedded migration that has not been recorded yet.
func Migrate(ctx context.Context, database *sql.DB) error {
	var exists int
	err := database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&exists)
	if err != nil {
		return fmt.Errorf("inspect schema: %w", err)
	}

	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if exists == 0 {
			if err := applyMigration(ctx, database, string(body), 1); err != nil {
				return fmt.Errorf("apply migration %s: %w", name, err)
			}
			exists = 1
			continue
		}
		// 0001_init.sql is idempotent only on a fresh database. Future
		// migrations get a version number and are recorded below.
		if name == "0001_init.sql" {
			continue
		}
		version := migrationVersion(name)
		var applied int
		if err := database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&applied); err != nil {
			return err
		}
		if applied > 0 {
			continue
		}
		if err := applyMigration(ctx, database, string(body), version); err != nil {
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
	}
	return nil
}

func migrationVersion(name string) int {
	var v int
	fmt.Sscanf(name, "%d", &v)
	return v
}

func applyMigration(ctx context.Context, database *sql.DB, script string, version int) (err error) {
	// Table rebuilds cannot drop a parent table while foreign keys are
	// enforced. Pin one connection, disable enforcement for the duration of
	// the migration, and verify the final schema before committing.
	conn, err := database.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer func() {
		// The connection returns to the pool, so never leave enforcement off.
		if _, fkErr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys=ON`); fkErr != nil && err == nil {
			err = fmt.Errorf("re-enable foreign keys after migration %d: %w", version, fkErr)
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := execScriptTx(ctx, tx, script); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, version, time.Now().Unix()); err != nil {
		return err
	}
	var violations int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		return err
	}
	if violations > 0 {
		return fmt.Errorf("migration %d leaves %d foreign key violations", version, violations)
	}
	return tx.Commit()
}

func execScriptTx(ctx context.Context, tx *sql.Tx, script string) error {
	for _, stmt := range splitSQLStatements(script) {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

func stripSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			newline := strings.IndexByte(s, '\n')
			if newline < 0 {
				return ""
			}
			s = s[newline+1:]
			continue
		}
		if strings.HasPrefix(s, "/*") {
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[2+end+2:]
			continue
		}
		return s
	}
}

// splitSQLStatements splits a migration script into SQL statements without
// treating semicolons inside quoted literals, comments or trigger bodies as
// statement terminators.
func splitSQLStatements(script string) []string {
	var statements []string
	var current strings.Builder
	runes := []rune(script)
	var quote rune
	inLineComment := false
	inBlockComment := false
	triggerDepth := 0
	caseDepth := 0
	wordStart := -1

	flushWord := func(index int) {
		if wordStart < 0 {
			return
		}
		word := strings.ToUpper(string(runes[wordStart:index]))
		statement := strings.TrimSpace(stripSQLComments(current.String()))
		if strings.HasPrefix(strings.ToUpper(statement), "CREATE TRIGGER") ||
			strings.HasPrefix(strings.ToUpper(statement), "CREATE TEMP TRIGGER") ||
			strings.HasPrefix(strings.ToUpper(statement), "CREATE TEMPORARY TRIGGER") {
			switch {
			case word == "BEGIN":
				triggerDepth++
			case word == "CASE" && triggerDepth > 0:
				// CASE ... END expressions inside the body use END too, so
				// they must not close the trigger's BEGIN block.
				caseDepth++
			case word == "END" && triggerDepth > 0:
				if caseDepth > 0 {
					caseDepth--
				} else {
					triggerDepth--
				}
			}
		}
		wordStart = -1
	}

	for i := 0; i < len(runes); i++ {
		r := runes[i]

		if inLineComment {
			current.WriteRune(r)
			if r == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			current.WriteRune(r)
			if r == '*' && i+1 < len(runes) && runes[i+1] == '/' {
				current.WriteRune(runes[i+1])
				i++
				inBlockComment = false
			}
			continue
		}
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				if i+1 < len(runes) && runes[i+1] == quote {
					current.WriteRune(runes[i+1])
					i++
					continue
				}
				quote = 0
			}
			continue
		}

		if r == '-' && i+1 < len(runes) && runes[i+1] == '-' {
			flushWord(i)
			inLineComment = true
			current.WriteRune(r)
			continue
		}
		if r == '/' && i+1 < len(runes) && runes[i+1] == '*' {
			flushWord(i)
			inBlockComment = true
			current.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' || r == '`' {
			wordStart = -1
			quote = r
			current.WriteRune(r)
			continue
		}
		if r == '[' {
			wordStart = -1
			current.WriteRune(r)
			for i++; i < len(runes); i++ {
				current.WriteRune(runes[i])
				if runes[i] == ']' {
					if i+1 < len(runes) && runes[i+1] == ']' {
						current.WriteRune(runes[i+1])
						i++
						continue
					}
					break
				}
			}
			continue
		}

		if r == ';' {
			flushWord(i)
			current.WriteRune(r)
			if triggerDepth == 0 {
				stmt := strings.TrimSpace(current.String())
				if stmt != "" {
					statements = append(statements, stmt)
				}
				current.Reset()
			}
			continue
		}

		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if wordStart < 0 {
				wordStart = i
			}
			current.WriteRune(r)
			continue
		}
		flushWord(i)
		current.WriteRune(r)
	}

	flushWord(len(runes))
	if stmt := strings.TrimSpace(current.String()); stmt != "" {
		statements = append(statements, stmt)
	}
	return statements
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	runes := []rune(s)
	if len(runes) > 80 {
		return string(runes[:80])
	}
	return s
}
