package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// TestADamagedDatabaseIsToldAndKept: a user hears before the first message that the
// sessions are lost, and where their file is; this session is saved in a new one.
func TestADamagedDatabaseIsToldAndKept(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	out := attachTestActivity(instance)
	db := instance.Workspace.StateDBPath
	instance.checkStorage(t.Context())
	if _, err := os.Stat(db); err == nil || out.Len() > 0 {
		t.Fatalf("where all is well the check made %s (%v) and said %q", db, err, out)
	}
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, []byte("garbage, not a database"), 0o600); err != nil {
		t.Fatal(err)
	}

	instance.checkStorage(t.Context())
	kept, err := filepath.Glob(db + ".damaged-*")
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept files: %q, %v", kept, err)
	}
	if got, err := os.ReadFile(kept[0]); err != nil || string(got) != "garbage, not a database" {
		t.Errorf("the kept file holds %q, %v", got, err)
	}
	for _, want := range []string{"cannot be read", "Nothing of it was deleted", filepath.Base(kept[0])} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the user reads %q, want %q in it", out, want)
		}
	}
	sess := sessionWithHistory(t, instance, []llm.Message{{Role: llm.RoleUser, Content: "hello"}})
	if active := newActiveSession(); !active.saveBestEffort(t.Context(), instance, sess) {
		t.Errorf("the session is not saved: %s", out)
	}
}

// TestAHomeThatCannotBeWrittenIsToldOnce: before the first message, in words, and not a
// second time when the save fails.
func TestAHomeThatCannotBeWrittenIsToldOnce(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	out := attachTestActivity(instance)
	sess := sessionWithHistory(t, instance, []llm.Message{{Role: llm.RoleUser, Content: "hello"}})
	// Not a matter of rights: whoever runs the tests may be root.
	projects := filepath.Dir(instance.Workspace.ProjectStateDir)
	if err := os.RemoveAll(projects); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projects, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	instance.checkStorage(t.Context())
	active := newActiveSession()
	if active.saveBestEffort(t.Context(), instance, sess) || active.isSaved() {
		t.Error("the session counts as saved")
	}
	got := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{"kode cannot save this session", "(not a directory)", "KODE_HOME"} {
		if strings.Count(got, want) != 1 {
			t.Errorf("the user reads %q, want %q in it once", got, want)
		}
	}
	if strings.Contains(got, "mkdir") || strings.Contains(got, "chmod") {
		t.Errorf("the user reads what the system call was, or what does not help: %q", got)
	}
	if got := instance.writeRemedy(instance.Workspace.HomeDir, syscall.EACCES); !strings.Contains(got, "  chmod -R u+w ") {
		t.Errorf("without the right to write the user reads %q", got)
	}
}

// SQLite has numbers for a full disk, and the one that comes first is called an I/O error.
func TestAFullDiskIsCalledOne(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	db, err := instance.StateDB.DB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(t.Context(), "PRAGMA max_page_count = 1;"); err != nil { // as if there were no room for more
		t.Fatal(err)
	}
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE more AS SELECT zeroblob(1 << 20) AS b;")
	if got := instance.notSaved(err); err == nil || got != "session not saved: the disk is full. Make room, and the next message saves all of it." {
		t.Errorf("the user reads %q of %v", got, err)
	}
}
