package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestSessionFilesCompareWithBeforeTheSession(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{MaxFileBytes: 1 << 10})
	const session, other = "01950000-0000-7000-8000-000000000001", "01950000-0000-7000-8000-000000000002"
	put := func(name, content string) {
		t.Helper()
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, content)
	}
	edit := func(name, from, to string) {
		t.Helper()
		execToolOK(t, reg, "read_file", map[string]any{"path": name})
		execToolOK(t, reg, "edit_file", map[string]any{"path": name, "old_text": from, "new_text": to})
	}
	for _, name := range []string{"twice.txt", "undone.txt", "gone.txt", "shell.txt", "link.txt", "before.txt", "between.txt"} {
		put(name, "one\n")
	}
	put("large.txt", "start\n"+strings.Repeat("0123456789abcdef\n", 100))

	reg.BeginTurn(other, 1)
	edit("before.txt", "one", "two")
	reg.EndTurn()
	reg.BeginTurn(session, 1)
	edit("twice.txt", "one", "two")
	edit("undone.txt", "one", "two")
	edit("shell.txt", "one", "two")
	edit("link.txt", "one", "two")
	edit("between.txt", "one", "two")
	edit("large.txt", "start", "begin")
	execToolOK(t, reg, "read_file", map[string]any{"path": "gone.txt"})
	execToolOK(t, reg, "delete_file", map[string]any{"path": "gone.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "new.txt", "content": "made\n"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "passing.txt", "content": "made\n"})
	reg.EndTurn()
	put("between.txt", "a shell command wrote this\n")
	reg.BeginTurn(session, 2)
	edit("between.txt", "a shell command", "kode")
	edit("twice.txt", "two", "three")
	edit("undone.txt", "two", "one")
	execToolOK(t, reg, "delete_file", map[string]any{"path": "passing.txt"})
	reg.EndTurn()
	put("shell.txt", "a shell command wrote this\n")
	put("never.txt", "made by a shell command\n")
	link := filepath.Join(env.ws.WorktreeRoot, "link.txt")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("twice.txt", link); err != nil {
		t.Fatal(err)
	}

	got, err := reg.SessionFiles(session)
	if err != nil {
		t.Fatal(err)
	}
	want := []tools.SessionFile{
		{Path: "between.txt", Before: "one\n", After: "kode wrote this\n", OthersToo: true},
		{Path: "gone.txt", Before: "one\n", Deleted: true},
		{Path: "large.txt", Unknown: "file exceeded checkpoint size limit"},
		{Path: "link.txt", Unknown: "path is a symbolic link"},
		{Path: "new.txt", After: "made\n", Created: true},
		{Path: "shell.txt", Before: "one\n", After: "a shell command wrote this\n", OthersToo: true},
		{Path: "twice.txt", Before: "one\n", After: "three\n"},
	}
	if len(got) != len(want) {
		t.Fatalf("files = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("file %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestSessionFilesNameBinaryFilesOnly(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	const session = "01950000-0000-7000-8000-000000000001"
	reg.BeginTurn(session, 1)
	execToolOK(t, reg, "write_file", map[string]any{"path": "a.bin", "content": "text\n"})
	reg.EndTurn()
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.bin", "x\x00y")
	got, err := reg.SessionFiles(session)
	if err != nil || len(got) != 1 || got[0].Unknown != "binary" || got[0].After != "" || !got[0].Created {
		t.Errorf("files = %+v, %v", got, err)
	}
}
