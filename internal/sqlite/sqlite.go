// Package sqlite manages lazy modernc.org/sqlite local connections configured
// in WAL mode with foreign keys, busy_timeout, and transactional schema migrations.
package sqlite

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // registers pure-Go "sqlite" database/sql driver with FTS5
)

// ErrClosed is returned when DB is requested after Close has been called.
var ErrClosed = errors.New("sqlite lazy database is closed")

// Migration defines a versioned schema change applied inside a transaction.
// Once released, a migration must never be edited: its SHA-256 is recorded when
// it is applied and checked on every open, so add a new version instead.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// LazyDB defers directory creation, connection opening, PRAGMA configuration,
// and schema migration until the first DB(ctx) call so CLI startup stays <30ms.
type LazyDB struct {
	path       string
	migrations []Migration
	sem        chan struct{}
	db         atomic.Pointer[sql.DB]
	closed     atomic.Bool
}

// NewLazy constructs a LazyDB without touching the filesystem.
func NewLazy(path string, migrations []Migration) *LazyDB {
	cloned := slices.Clone(migrations)
	slices.SortFunc(cloned, func(a, b Migration) int {
		return cmp.Compare(a.Version, b.Version)
	})
	return &LazyDB{
		path:       path,
		migrations: cloned,
		sem:        make(chan struct{}, 1),
	}
}

// DB opens and migrates the SQLite database on first call and returns the shared *sql.DB.
func (l *LazyDB) DB(ctx context.Context) (*sql.DB, error) {
	if l.closed.Load() {
		return nil, ErrClosed
	}
	if existing := l.db.Load(); existing != nil {
		return existing, nil
	}

	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-l.sem }()

	if l.closed.Load() {
		return nil, ErrClosed
	}
	if existing := l.db.Load(); existing != nil {
		return existing, nil
	}

	opened, err := openAndMigrate(ctx, l.path, l.migrations)
	if err != nil {
		return nil, err
	}
	l.db.Store(opened)
	return opened, nil
}

// Close closes the underlying *sql.DB if it was opened. Safe to call when unopened.
func (l *LazyDB) Close() error {
	l.sem <- struct{}{}
	defer func() { <-l.sem }()

	l.closed.Store(true)
	existing := l.db.Swap(nil)
	if existing == nil {
		return nil
	}
	return existing.Close()
}

func openAndMigrate(ctx context.Context, path string, migrations []Migration) (*sql.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("sqlite database path is required")
	}
	if err := ValidateMigrations(migrations); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create sqlite directory: %w", err)
	}
	unlock, err := lockFile(ctx, path+".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()

	dsn := buildWALDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// Single writer pool prevents intra-process SQLITE_BUSY contention while WAL allows fast reads.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", path, err)
	}
	if err := runMigrations(ctx, db, migrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	reclaimFreePages(ctx, db)
	return db, nil
}

// minReclaimBytes is how much free space in the file is worth rewriting it for.
const minReclaimBytes = 8 << 20

// reclaimFreePages gives the disk space back when more than half of the file is
// free pages, as after a migration that moves large tables. SQLite reuses free
// pages, so a failure (another process writes, no space for the copy) costs
// nothing and is ignored.
func reclaimFreePages(ctx context.Context, db *sql.DB) {
	var free, pages, pageSize int64
	if err := db.QueryRowContext(ctx, `
		SELECT f.freelist_count, p.page_count, s.page_size
		FROM pragma_freelist_count f, pragma_page_count p, pragma_page_size s;`,
	).Scan(&free, &pages, &pageSize); err != nil || free*pageSize < minReclaimBytes || free*2 < pages {
		return
	}
	_, _ = db.ExecContext(ctx, "VACUUM; PRAGMA wal_checkpoint(TRUNCATE);")
}

// lockFile holds an exclusive flock on path so that kode processes opening the
// same state.db for the first time switch it to WAL and run migrations one at a
// time; without it both apply migration 1 and one fails with "table already exists".
func lockFile(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open sqlite lock %s: %w", path, err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func buildWALDSN(path string) string {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	// BEGIN IMMEDIATE takes the write lock when a transaction starts, so a second
	// process waits out busy_timeout. A deferred transaction that read first fails
	// with SQLITE_BUSY at its first write, and busy_timeout cannot help it.
	q.Add("_txlock", "immediate")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: q.Encode(),
	}
	return u.String()
}

// ValidateMigrations reports the first structural problem in a migration set:
// a version that is not positive, a duplicate version, or an empty name or SQL.
func ValidateMigrations(migrations []Migration) error {
	seen := make(map[int]struct{}, len(migrations))
	for _, m := range migrations {
		if m.Version <= 0 {
			return fmt.Errorf("migration version must be > 0 (got %d)", m.Version)
		}
		if _, dup := seen[m.Version]; dup {
			return fmt.Errorf("duplicate migration version %d", m.Version)
		}
		seen[m.Version] = struct{}{}
		if strings.TrimSpace(m.Name) == "" || strings.TrimSpace(m.SQL) == "" {
			return fmt.Errorf("migration %d has an empty name or SQL", m.Version)
		}
	}
	return nil
}

func runMigrations(ctx context.Context, db *sql.DB, migrations []Migration) error {
	const createTableSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	checksum TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
	if _, err := db.ExecContext(ctx, createTableSQL); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}
	applied, err := loadAppliedVersions(ctx, db)
	if err != nil {
		return err
	}

	// A version this binary does not know means a newer kode already migrated
	// the file; running on would read and write tables of an unknown shape.
	known := make(map[int]bool, len(migrations))
	for _, m := range migrations {
		known[m.Version] = true
	}
	versions := slices.Sorted(maps.Keys(applied))
	for _, v := range slices.Backward(versions) {
		if !known[v] {
			return fmt.Errorf("state.db has schema migration %d, which this kode does not know: "+
				"it was opened by a newer kode, so upgrade kode instead of running an older binary", v)
		}
	}

	// Migrations are sorted, so a mismatch stops before any later version runs.
	for _, m := range migrations {
		if sum, ok := applied[m.Version]; ok {
			if sum != Checksum(m.SQL) {
				return fmt.Errorf("migration %d (%s) changed after it was applied: "+
					"never edit a released migration, add a new version instead", m.Version, m.Name)
			}
			continue
		}
		if err := applyOneMigration(ctx, db, m); err != nil {
			return err
		}
	}
	return nil
}

// Checksum is the SHA-256 recorded in schema_migrations for a migration's SQL.
func Checksum(sqlText string) string {
	sum := sha256.Sum256([]byte(sqlText))
	return hex.EncodeToString(sum[:])
}

// loadAppliedVersions maps each applied version to the checksum recorded for it.
func loadAppliedVersions(ctx context.Context, db *sql.DB) (map[int]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT version, checksum FROM schema_migrations;")
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int]string)
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			return nil, fmt.Errorf("scan migration version: %w", err)
		}
		out[v] = sum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate applied migrations: %w", err)
	}
	return out, nil
}

func applyOneMigration(ctx context.Context, db *sql.DB, m Migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d (%s): %w", m.Version, m.Name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("exec migration %d (%s): %w", m.Version, m.Name, err)
	}
	nowUTC := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?);",
		m.Version,
		m.Name,
		Checksum(m.SQL),
		nowUTC,
	); err != nil {
		return fmt.Errorf("record migration %d (%s): %w", m.Version, m.Name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d (%s): %w", m.Version, m.Name, err)
	}
	return nil
}
