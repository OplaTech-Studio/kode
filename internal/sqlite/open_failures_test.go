package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestLazyDBRefusesUnusablePaths(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		path func(t *testing.T) string
		want string
	}{
		{
			name: "blank path",
			path: func(*testing.T) string { return " \t " },
			want: "database path is required",
		},
		{
			name: "parent is a regular file",
			path: func(*testing.T) string { return filepath.Join(blocker, "state.db") },
			want: "create the folder of state.db",
		},
		{
			name: "lock path is a directory",
			path: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "state.db")
				if err := os.Mkdir(p+".lock", 0o700); err != nil {
					t.Fatal(err)
				}
				return p
			},
			want: "open the lock of the database",
		},
		{
			name: "database path is a directory",
			path: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "state.db")
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
				return p
			},
			want: "state.db: unable to open database file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lazy := sqlite.NewLazy(tt.path(t), nil)
			t.Cleanup(func() { _ = lazy.Close() })
			_, err := lazy.DB(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DB error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestLazyDBRefusesMalformedSchemaHistory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "missing checksum column",
			sql:  "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL);",
			want: "query applied migrations",
		},
		{
			name: "non-numeric version",
			sql: "CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, checksum TEXT NOT NULL);" +
				"INSERT INTO schema_migrations VALUES ('one', 'sum');",
			want: "scan migration version",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "state.db")
			raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(t.Context(), tt.sql); err != nil {
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}

			lazy := sqlite.NewLazy(dbPath, []sqlite.Migration{
				{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"},
			})
			t.Cleanup(func() { _ = lazy.Close() })
			_, err = lazy.DB(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DB error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestLazyDBRollsBackWhenMigrationDropsItsOwnHistory(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	broken := sqlite.NewLazy(dbPath, []sqlite.Migration{
		{Version: 1, Name: "drop_history", SQL: "DROP TABLE schema_migrations;"},
	})
	if _, err := broken.DB(ctx); err == nil || !strings.Contains(err.Error(), "record migration 1") {
		t.Fatalf("DB error = %v, want a failure recording migration 1", err)
	}
	if err := broken.Close(); err != nil {
		t.Fatal(err)
	}

	good := sqlite.NewLazy(dbPath, []sqlite.Migration{
		{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"},
	})
	t.Cleanup(func() { _ = good.Close() })
	db, err := good.DB(ctx)
	if err != nil {
		t.Fatalf("reopen after rolled back migration: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations WHERE version = 1;").Scan(&n); err != nil || n != 1 {
		t.Fatalf("applied migration 1 count = %d (err %v), want 1", n, err)
	}
}

// A file that is no database is kept as it is under another name, by one process alone,
// and only where somebody hears of it.
func TestLazyDBKeepsADamagedFile(t *testing.T) {
	t.Parallel()
	notes := []sqlite.Migration{{Version: 1, Name: "create_notes", SQL: "CREATE TABLE notes (id INTEGER PRIMARY KEY);"}}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	files := map[string]string{"": "garbage, not a database\n", "-wal": "the last changes", "-shm": "their index"}
	for part, content := range files {
		if err := os.WriteFile(dbPath+part, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	silent := sqlite.NewLazy(dbPath, notes)
	if _, err := silent.DB(t.Context()); !sqlite.IsDamaged(err) || sqlite.MayPass(err) {
		t.Errorf("without anybody to tell the error is %v", err)
	}
	if err := silent.Close(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var told []string
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			lazy := sqlite.NewLazy(dbPath, notes)
			lazy.KeepDamaged(func(kept string) { mu.Lock(); defer mu.Unlock(); told = append(told, kept) })
			db, err := lazy.DB(t.Context())
			if err == nil {
				_, err = db.ExecContext(t.Context(), "INSERT INTO notes DEFAULT VALUES;")
			}
			if err = errors.Join(err, lazy.Close()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(told) != 1 {
		t.Fatalf("the file was moved %d times: %q", len(told), told)
	}
	for part, want := range files {
		if got, err := os.ReadFile(told[0] + part); err != nil || string(got) != want {
			t.Errorf("%s is %q, %v; want %q", told[0]+part, got, err, want)
		}
	}
}
