package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestLazyDBDefersFilesystemAccessAndAppliesWALAndMigrations(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dbPath := filepath.Join(base, "projects", "-test-repo", "state.db")

	migrations := []sqlite.Migration{
		{
			Version: 1,
			Name:    "create_notes_and_fts",
			SQL: `
CREATE TABLE notes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	worktree_root TEXT NOT NULL,
	body TEXT NOT NULL
);
CREATE VIRTUAL TABLE notes_fts USING fts5(body);
`,
		},
		{
			Version: 2,
			Name:    "seed_note",
			SQL: `
INSERT INTO notes (worktree_root, body) VALUES ('/repo', 'merkle tree ast chunking');
INSERT INTO notes_fts (rowid, body) VALUES (1, 'merkle tree ast chunking');
`,
		},
	}

	lazy := sqlite.NewLazy(dbPath, migrations)
	t.Cleanup(func() { _ = lazy.Close() })

	// Lazy discipline (<30ms startup): NewLazy must not create directories or files.
	if _, err := os.Stat(filepath.Dir(dbPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected project state dir not to exist before DB(ctx), got err=%v", err)
	}

	ctx := context.Background()
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatalf("lazy.DB: %v", err)
	}

	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var fkEnabled int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fkEnabled); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Errorf("foreign_keys = %d, want 1", fkEnabled)
	}

	var walLimit int
	if err := db.QueryRowContext(ctx, "PRAGMA journal_size_limit;").Scan(&walLimit); err != nil || walLimit != 16<<20 {
		t.Errorf("the log beside the database keeps any size: limit %d, %v", walLimit, err)
	}

	// Verify FTS5 virtual table search works out of the box with modernc.org/sqlite.
	var matched string
	err = db.QueryRowContext(ctx, "SELECT body FROM notes_fts WHERE notes_fts MATCH 'merkle';").Scan(&matched)
	if err != nil {
		t.Fatalf("query notes_fts: %v", err)
	}
	if matched != "merkle tree ast chunking" {
		t.Errorf("matched = %q", matched)
	}

	if err := lazy.Close(); err != nil {
		t.Fatalf("Close first instance: %v", err)
	}

	// Reopening with the same + one new migration must skip v1/v2 idempotently and apply only v3.
	migrationsV3 := append(migrations, sqlite.Migration{
		Version: 3,
		Name:    "add_second_note",
		SQL:     `INSERT INTO notes (worktree_root, body) VALUES ('/wt2', 'second worktree');`,
	})
	lazy2 := sqlite.NewLazy(dbPath, migrationsV3)
	t.Cleanup(func() { _ = lazy2.Close() })

	db2, err := lazy2.DB(ctx)
	if err != nil {
		t.Fatalf("reopen lazy2.DB: %v", err)
	}
	var count int
	if err := db2.QueryRowContext(ctx, "SELECT COUNT(*) FROM notes;").Scan(&count); err != nil {
		t.Fatalf("count notes: %v", err)
	}
	if count != 2 {
		t.Errorf("notes count = %d, want 2", count)
	}
}

func TestLazyDBCloseWithoutOpenIsNoOp(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "unused", "state.db")
	lazy := sqlite.NewLazy(dbPath, nil)
	if err := lazy.Close(); err != nil {
		t.Fatalf("Close unopened LazyDB: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(dbPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected unused directory never created")
	}
	if _, err := lazy.DB(context.Background()); !errors.Is(err, sqlite.ErrClosed) {
		t.Errorf("expected ErrClosed after Close(), got %v", err)
	}
}

func TestLazyDBRollsBackFailedMigration(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	badMigrations := []sqlite.Migration{
		{
			Version: 1,
			Name:    "broken_step",
			SQL: `
CREATE TABLE partial_tbl (id INTEGER PRIMARY KEY);
THIS IS INVALID SQL SYNTAX;
`,
		},
	}

	lazy := sqlite.NewLazy(dbPath, badMigrations)
	t.Cleanup(func() { _ = lazy.Close() })

	if _, err := lazy.DB(context.Background()); err == nil {
		t.Fatalf("expected error from invalid SQL migration, got nil")
	}
}

func TestLazyDBConcurrentFirstOpenFromSeparateProcesses(t *testing.T) {
	t.Parallel()

	// Two kode processes on one repo open state.db at the same moment. Each
	// LazyDB has its own *sql.DB, which models a separate process.
	dbPath := filepath.Join(t.TempDir(), "state.db")
	migrations := []sqlite.Migration{
		{Version: 1, Name: "create_a", SQL: "CREATE TABLE a (id INTEGER PRIMARY KEY);"},
		{Version: 2, Name: "create_b", SQL: "CREATE TABLE b (id INTEGER PRIMARY KEY);"},
	}

	const opens = 8
	errs := make(chan error, opens)
	for range opens {
		go func() {
			lazy := sqlite.NewLazy(dbPath, migrations)
			defer func() { _ = lazy.Close() }()
			_, err := lazy.DB(context.Background())
			errs <- err
		}()
	}
	for range opens {
		if err := <-errs; err != nil {
			t.Errorf("concurrent first open: %v", err)
		}
	}
}

func TestLazyDBRejectsMigrationEditedAfterItWasApplied(t *testing.T) {
	t.Parallel()

	// Users who already ran version 1 never re-run it, so editing it in place
	// would leave their schema different from everyone else's without a word.
	dbPath := filepath.Join(t.TempDir(), "state.db")
	open := func(m ...sqlite.Migration) error {
		lazy := sqlite.NewLazy(dbPath, m)
		defer func() { _ = lazy.Close() }()
		_, err := lazy.DB(context.Background())
		return err
	}
	v1 := sqlite.Migration{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"}
	if err := open(v1); err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := open(v1); err != nil {
		t.Fatalf("reopen with the same migration: %v", err)
	}

	edited := v1
	edited.SQL = "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT);"
	v2 := sqlite.Migration{Version: 2, Name: "create_tags", SQL: "CREATE TABLE tags (id INTEGER PRIMARY KEY);"}
	err := open(edited, v2)
	if err == nil || !strings.Contains(err.Error(), "migration 1 (create_notes) changed after it was applied") {
		t.Fatalf("open with edited migration: err = %v, want a checksum mismatch for migration 1", err)
	}

	// Nothing after the mismatch may run.
	lazy := sqlite.NewLazy(dbPath, []sqlite.Migration{v1})
	t.Cleanup(func() { _ = lazy.Close() })
	db, err := lazy.DB(context.Background())
	if err != nil {
		t.Fatalf("open without migrations: %v", err)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE name = 'tags'").Scan(&n); err != nil || n != 0 {
		t.Errorf("tags table exists = %d (err %v), want migration 2 not applied", n, err)
	}
}

func TestLazyDBRefusesSchemaFromNewerBinary(t *testing.T) {
	t.Parallel()

	// An older kode would read and write tables whose shape it does not know.
	dbPath := filepath.Join(t.TempDir(), "state.db")
	v1 := sqlite.Migration{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"}
	v2 := sqlite.Migration{Version: 2, Name: "create_tags", SQL: "CREATE TABLE tags (id INTEGER PRIMARY KEY);"}

	newer := sqlite.NewLazy(dbPath, []sqlite.Migration{v1, v2})
	if _, err := newer.DB(context.Background()); err != nil {
		t.Fatalf("open with newer binary: %v", err)
	}
	if err := newer.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	for name, known := range map[string][]sqlite.Migration{
		"older binary":          {v1},
		"binary without schema": nil,
	} {
		older := sqlite.NewLazy(dbPath, known)
		_, err := older.DB(context.Background())
		_ = older.Close()
		if err == nil || !strings.Contains(err.Error(), "migration 2") || !strings.Contains(err.Error(), "newer kode") {
			t.Errorf("%s: err = %v, want a refusal naming migration 2 and a newer kode", name, err)
		}
	}
}

func TestWriteTransactionsWaitForAnotherHandle(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	migrations := []sqlite.Migration{{Version: 1, Name: "kv", SQL: "CREATE TABLE kv (k TEXT PRIMARY KEY);"}}
	first := sqlite.NewLazy(dbPath, migrations)
	second := sqlite.NewLazy(dbPath, migrations)
	t.Cleanup(func() { _ = first.Close(); _ = second.Close() })

	ctx := context.Background()
	dbA, err := first.DB(ctx)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	dbB, err := second.DB(ctx)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}

	writeTx := func(db *sql.DB, key string, pause time.Duration) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM kv;").Scan(&n); err != nil {
			return err
		}
		time.Sleep(pause)
		if _, err := tx.ExecContext(ctx, "INSERT INTO kv (k) VALUES (?);", key); err != nil {
			return err
		}
		return tx.Commit()
	}

	errB := make(chan error, 1)
	errA := make(chan error, 1)
	go func() { errA <- writeTx(dbA, "a", 200*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	go func() { errB <- writeTx(dbB, "b", 0) }()
	if err := <-errA; err != nil {
		t.Errorf("first writer: %v", err)
	}
	if err := <-errB; err != nil {
		t.Errorf("second writer: %v", err)
	}
}

func TestOpenGivesBackSpaceALargeMigrationFreed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	migrations := []sqlite.Migration{
		{Version: 1, Name: "big", SQL: `CREATE TABLE big (b BLOB); INSERT INTO big VALUES (zeroblob(48 << 20));
			CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT); INSERT INTO notes VALUES (7, 'kept');`},
		{Version: 2, Name: "drop_big", SQL: "DROP TABLE big;"},
	}
	var sizes []int64
	for n := range migrations {
		lazy := sqlite.NewLazy(path, migrations[:n+1])
		db, err := lazy.DB(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var id int
		if err := db.QueryRowContext(ctx, "SELECT id FROM notes WHERE body = 'kept';").Scan(&id); err != nil || id != 7 {
			t.Errorf("the note after migration %d: id %d, %v", n+1, id, err)
		}
		var size int64
		for _, f := range []string{path, path + "-wal"} {
			info, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			size += info.Size()
		}
		sizes = append(sizes, size)
		if err := lazy.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if sizes[0] < 48<<20 || sizes[1] > 1<<20 {
		t.Errorf("file sizes %d, want the second small", sizes)
	}
}

func TestValidateMigrationsRejectsMalformedSets(t *testing.T) {
	t.Parallel()

	ok := sqlite.Migration{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"}
	tests := []struct {
		name string
		set  []sqlite.Migration
		want string
	}{
		{"valid set", []sqlite.Migration{ok, {Version: 2, Name: "b", SQL: "SELECT 1;"}}, ""},
		{"zero version", []sqlite.Migration{{Version: 0, Name: "a", SQL: "SELECT 1;"}}, "must be > 0"},
		{"negative version", []sqlite.Migration{{Version: -3, Name: "a", SQL: "SELECT 1;"}}, "must be > 0"},
		{"duplicate version", []sqlite.Migration{ok, ok}, "duplicate migration version 1"},
		{"empty name", []sqlite.Migration{{Version: 1, Name: " ", SQL: "SELECT 1;"}}, "empty name or SQL"},
		{"empty SQL", []sqlite.Migration{{Version: 1, Name: "a", SQL: " \n\t"}}, "empty name or SQL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := sqlite.ValidateMigrations(tt.set)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("ValidateMigrations = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateMigrations = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestLazyDBRefusesEmptyMigrationBeforeTouchingDisk(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "state")
	lazy := sqlite.NewLazy(filepath.Join(dir, "state.db"), []sqlite.Migration{{Version: 1, Name: "noop", SQL: ""}})
	t.Cleanup(func() { _ = lazy.Close() })

	if _, err := lazy.DB(context.Background()); err == nil {
		t.Fatal("expected an empty migration to be refused")
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state dir was created for a refused migration set: %v", err)
	}
}
