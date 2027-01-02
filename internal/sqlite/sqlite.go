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
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	driver "modernc.org/sqlite" // registers pure-Go "sqlite" database/sql driver with FTS5
	sqlite3 "modernc.org/sqlite/lib"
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
	onDamaged  func(kept string)
}

// LooksDamaged reports whether the file is no database, by its first bytes. It opens
// nothing else, so it may be asked before the first DB.
func (l *LazyDB) LooksDamaged() bool { return holdsSomethingElse(l.path) }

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

// KeepDamaged has a file that is no readable database moved aside, under a name of its
// own beside it, and a new one begun. told gets that name. Without it, as when nobody
// would hear of it, such a file is an error. Nothing of it is ever changed or deleted. It
// is to be called before the first DB.
func (l *LazyDB) KeepDamaged(told func(kept string)) { l.onDamaged = told }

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

	opened, kept, err := openAndMigrate(ctx, l.path, l.migrations, l.onDamaged != nil)
	if kept != "" {
		l.onDamaged(kept)
	}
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

// openAndMigrate opens the file at path. With keepDamaged it moves one that is damaged
// aside first, and kept is where it is then.
func openAndMigrate(ctx context.Context, path string, migrations []Migration, keepDamaged bool) (db *sql.DB, kept string, err error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", errors.New("sqlite database path is required")
	}
	if err := ValidateMigrations(migrations); err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, "", fmt.Errorf("create the folder of %s: %w", filepath.Base(path), err)
	}
	// Two processes that find the same damaged file move it once: the second one waits
	// here and opens the new one.
	unlock, err := lockFile(ctx, path+".lock")
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	if db, err = openFile(ctx, path, migrations); keepDamaged && IsDamaged(err) {
		if kept, err = moveAside(path); err != nil {
			return nil, "", err
		}
		db, err = openFile(ctx, path, migrations)
	}
	if IsFull(err) { // SQLite calls it an I/O error here
		err = fmt.Errorf("the disk is full: %w", err)
	}
	return db, kept, err
}

// errNoDatabase is a file with something else in it. SQLite is not let near one: it would
// delete the changes that wait beside it.
var errNoDatabase = errors.New("the file is damaged: it does not begin like a database")

// holdsSomethingElse reports whether the file at path begins like no database. One that is
// empty, missing or cannot be read is for SQLite to judge.
func holdsSomethingElse(path string) bool {
	const magic = "SQLite format 3\x00"
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, len(magic))
	n, _ := io.ReadFull(f, head)
	return n > 0 && string(head[:n]) != magic
}

// IsDamaged reports whether err says that the file is no database, or a broken one.
func IsDamaged(err error) bool {
	if errors.Is(err, errNoDatabase) {
		return true
	}
	return slices.Contains([]int{sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT}, code(err))
}

// IsFull reports whether err says that the disk has no room left.
func IsFull(err error) bool {
	failure, ok := errors.AsType[*driver.Error](err)
	return ok && (failure.Code()&0xff == sqlite3.SQLITE_FULL || failure.Code() == sqlite3.SQLITE_IOERR_SHMSIZE)
}

// MayPass reports whether err says that the database cannot be written for now: a disk that is
// full or gone, or another process that holds the database.
func MayPass(err error) bool {
	return slices.Contains([]int{sqlite3.SQLITE_FULL, sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY, sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED}, code(err))
}

// code is which failure of SQLite err is, without what tells the kinds of one apart, or -1.
func code(err error) int {
	if failure, ok := errors.AsType[*driver.Error](err); ok {
		return failure.Code() & 0xff
	}
	return -1
}

// moveAside renames the database at path and the files that SQLite keeps beside it, which
// may hold what is not in it yet. They go first: were kode killed in between, a new
// database would take them for its own.
func moveAside(path string) (kept string, err error) {
	name := path + ".damaged-" + time.Now().Format("20060102-150405")
	kept = name
	for n := 2; ; n++ { // a rename would replace what was kept before
		if _, err := os.Lstat(kept); err != nil {
			break
		}
		kept = fmt.Sprintf("%s-%d", name, n)
	}
	for _, part := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(path+part, kept+part); err != nil && (part == "" || !errors.Is(err, fs.ErrNotExist)) {
			return "", fmt.Errorf("%s is damaged and cannot be moved aside: %w", path, err)
		}
	}
	return kept, nil
}

func openFile(ctx context.Context, path string, migrations []Migration) (*sql.DB, error) {
	if holdsSomethingElse(path) {
		return nil, fmt.Errorf("open %s: %w", path, errNoDatabase)
	}
	dsn := buildWALDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Single writer pool prevents intra-process SQLITE_BUSY contention while WAL allows fast reads.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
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
		return nil, fmt.Errorf("open the lock of the database: %w", err)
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
	// Else the file beside the database keeps the size that its largest hour gave it.
	q.Add("_pragma", "journal_size_limit(16777216)")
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
