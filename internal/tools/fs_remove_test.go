package tools_test

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// treeOf maps every file below root, git metadata aside, to its mode and content.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() == ".git" {
			return fs.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			tree[rel] = info.Mode().Type().String()
			return nil
		}
		data, err := os.ReadFile(p)
		tree[rel] = fmt.Sprintf("%o %s", info.Mode().Perm(), data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

type toolCall struct {
	name string
	args map[string]any
}

func del(path string) toolCall { return toolCall{"delete_file", map[string]any{"path": path}} }
func move(from, to string) toolCall {
	return toolCall{"move_file", map[string]any{"path": from, "new_path": to}}
}
func write(path, content string) toolCall {
	return toolCall{"write_file", map[string]any{"path": path, "content": content}}
}
func edit(path, from, to string) toolCall {
	return toolCall{"edit_file", map[string]any{"path": path, "old_text": from, "new_text": to}}
}

// Whatever a session does with these tools, /rewind to its start gives back the
// tree from before, and rewinding later turns gives back the one in between.
func TestRewindUndoesDeletesAndMoves(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		turns [][]toolCall
		want  map[string]string // after the turns
	}{
		{"a deleted file", [][]toolCall{{del("a")}}, map[string]string{"dir/b": "600 B", "run.sh": "755 \x00sh"}},
		{"a deleted binary file with its mode", [][]toolCall{{del("run.sh")}}, map[string]string{"a": "600 A", "dir/b": "600 B"}},
		{"a moved file", [][]toolCall{{move("run.sh", "new/deep/x")}}, map[string]string{"a": "600 A", "dir/b": "600 B", "new/deep/x": "755 \x00sh"}},
		{"moved twice, then edited", [][]toolCall{{move("a", "x")}, {move("x", "0")}, {edit("0", "A", "A2")}},
			map[string]string{"0": "600 A2", "dir/b": "600 B", "run.sh": "755 \x00sh"}},
		{"moved, edited and deleted in one turn", [][]toolCall{{move("a", "x"), edit("x", "A", "A2"), del("x")}},
			map[string]string{"dir/b": "600 B", "run.sh": "755 \x00sh"}},
		{"two files swapped", [][]toolCall{{move("a", "tmp"), move("dir/b", "a"), move("tmp", "dir/b")}},
			map[string]string{"a": "600 B", "dir/b": "600 A", "run.sh": "755 \x00sh"}},
		{"moved there and back", [][]toolCall{{move("a", "x")}, {move("x", "a")}},
			map[string]string{"a": "600 A", "dir/b": "600 B", "run.sh": "755 \x00sh"}},
		{"deleted, then written anew", [][]toolCall{{del("a"), write("a", "new")}, {del("a")}, {write("a", "newer")}},
			map[string]string{"a": "644 newer", "dir/b": "600 B", "run.sh": "755 \x00sh"}},
		{"a new file deleted again", [][]toolCall{{write("n", "N")}, {del("n")}},
			map[string]string{"a": "600 A", "dir/b": "600 B", "run.sh": "755 \x00sh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			root := env.ws.WorktreeRoot
			writeWorktreeFile(t, root, "a", "A")
			writeWorktreeFile(t, root, "dir/b", "B")
			writeWorktreeFile(t, root, "run.sh", "\x00sh")
			if err := os.Chmod(filepath.Join(root, "run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
			before := []map[string]string{treeOf(t, root)}
			for i, calls := range tc.turns {
				reg.BeginTurn("s", i+1)
				for _, c := range calls {
					execToolOK(t, reg, c.name, c.args)
				}
				reg.EndTurn()
				before = append(before, treeOf(t, root))
			}
			if got := before[len(tc.turns)]; !maps.Equal(got, tc.want) {
				t.Fatalf("the turns left %q, want %q", got, tc.want)
			}
			for turn := len(tc.turns); turn >= 1; turn-- {
				plan, err := reg.PlanRestore("s", turn)
				if err != nil {
					t.Fatal(err)
				}
				out, err := reg.ExecuteRestore(context.Background(), plan, true)
				if err != nil || len(out.Skipped) != 0 {
					t.Fatalf("rewind to turn %d: %+v, %v", turn, out, err)
				}
				if got := treeOf(t, root); !maps.Equal(got, before[turn-1]) {
					t.Errorf("rewind to turn %d gave %q, want %q", turn, got, before[turn-1])
				}
			}
		})
	}
}

// A moved file whose old name was taken since stays where it is: removing it
// there without putting it back would lose it.
func TestRewindNeverLosesAMovedFile(t *testing.T) {
	t.Parallel()

	for _, late := range []bool{false, true} { // taken before or after the plan is made
		env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
		root := env.ws.WorktreeRoot
		writeWorktreeFile(t, root, "z", "Z")
		writeWorktreeFile(t, root, "other", "O")
		reg.BeginTurn("s", 1)
		execToolOK(t, reg, "move_file", move("z", "y").args)
		reg.BeginTurn("s", 2)
		execToolOK(t, reg, "move_file", move("y", "a").args)
		execToolOK(t, reg, "delete_file", del("other").args)
		reg.EndTurn()

		if !late {
			writeWorktreeFile(t, root, "z", "by hand")
		}
		plan, err := reg.PlanRestore("s", 1)
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFile(t, root, "z", "by hand")
		out, err := reg.ExecuteRestore(context.Background(), plan, true)
		if err != nil || len(out.Skipped) != 2 {
			t.Errorf("late %v: %+v, %v; want both names of the moved file skipped", late, out, err)
		}
		want := map[string]string{"z": "600 by hand", "a": "600 Z", "other": "600 O"}
		if got := treeOf(t, root); !maps.Equal(got, want) {
			t.Errorf("late %v: the tree is %q, want %q", late, got, want)
		}
	}
}

func TestDeleteAndMoveRefuse(t *testing.T) {
	t.Parallel()

	env, reg := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "acceptEdits", DenyPaths: []string{"secrets/**"}})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "a", "A")
	writeWorktreeFile(t, root, "b", "B")
	writeWorktreeFile(t, root, "read", "R")
	writeWorktreeFile(t, root, "dir/x", "X")
	writeWorktreeFile(t, root, "secrets/key", "K")
	writeWorktreeFile(t, root, ".git/config", "G")
	writeWorktreeFile(t, filepath.Dir(root), "outside", "O")
	for link, target := range map[string]string{"link": "a", "s": "secrets", "g": ".git", "up": ".."} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(root, "b"), filepath.Join(root, "b2")); err != nil {
		t.Fatal(err)
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "read"})
	writeWorktreeFile(t, root, "read2", "read too")
	execToolOK(t, reg, "read_file", map[string]any{"path": "read2"})
	writeWorktreeFile(t, root, "read", "changed by hand")
	writeWorktreeFile(t, root, "read2", "changed by hand")
	before := treeOf(t, root)

	for _, tc := range []struct {
		call toolCall
		says string
	}{
		{del(""), "path is required"},
		{del("none"), "does not exist"},
		{del("dir"), "is a folder"},
		{del("link"), "symbolic link"},
		{del("."), "is a whole directory of the project"},
		{del("../outside"), "outside the project"},
		{del("up/outside"), "outside the project"},
		{del(".git/config"), ".git metadata"},
		{del("g/config"), ".git metadata"},
		{del("secrets/key"), "deny_paths"},
		{del("s/key"), "deny_paths"},
		{del("read"), "changed since it was read"},
		{del(filepath.Join(env.ws.HomeDir, ".env")), "outside the project"},
		{move("a", ""), "path is required"},
		{move("none", "x"), "does not exist"},
		{move("a", "b"), "b already exists"},
		{move("a", "dir"), "dir already exists"},
		{move("a", "link"), "link already exists"},
		{move("b", "b2"), "another name of the same file"},
		{move("a", "a"), "another name of the same file"},
		{move("a", "../x"), "outside the project"},
		{move("a", "up/x"), "outside the project"},
		{move("a", ".git/hooks/x"), ".git metadata"},
		{move("a", "g/x"), ".git metadata"},
		{move("a", "b/x"), "not a directory"},
		{move("secrets/key", "x"), "deny_paths"},
		{move("s/key", "x"), "deny_paths"},
		{move("read2", "x"), "changed since it was read"},
	} {
		out, err := reg.Execute(context.Background(), tc.call.name, mustJSON(t, tc.call.args))
		if err != nil || !out.IsError || !strings.Contains(out.Content, tc.says) {
			t.Errorf("%v: %q (error %v), %v; want %q", tc.call, out.Content, out.IsError, err, tc.says)
		}
	}
	if got := treeOf(t, root); !maps.Equal(got, before) {
		t.Errorf("the refused calls left %q, want %q", got, before)
	}
}

// A file that has changed since it was read is refused once: a picture that a program has
// filled cannot be read again, so there has to be a way on.
func TestAChangedFileGoesWhenItIsAskedForAgain(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	root := env.ws.WorktreeRoot
	for _, call := range []toolCall{del("made"), move("made", "there")} {
		execToolOK(t, reg, "write_file", map[string]any{"path": "made", "content": "x"})
		writeWorktreeFile(t, root, "made", "\x00\x01 filled by a program")
		for i, says := range []string{"changed since it was read", ""} {
			out, err := reg.Execute(context.Background(), call.name, mustJSON(t, call.args))
			if err != nil || out.IsError != (i == 0) || !strings.Contains(out.Content, says) {
				t.Errorf("%v, time %d: %q (error %v), %v", call, i+1, out.Content, out.IsError, err)
			}
		}
	}
	if got, err := os.ReadFile(filepath.Join(root, "there")); err != nil || !strings.Contains(string(got), "filled by a program") {
		t.Errorf("the moved file holds %q, %v", got, err)
	}
}

func TestDeleteAndMoveAskFirst(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "default")
	var asked []string
	answer := func() {}
	approve := false
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(p ui.EditPrompt) (ui.ApprovalResult, error) {
			asked = append(asked, fmt.Sprintf("%s %s %q %s", p.Operation, p.Path, p.OldContent, p.NewPath))
			answer()
			return ui.ApprovalResult{Approved: approve, Choice: ui.ChoiceYes}, nil
		}}
	})
	run := func(c toolCall) string {
		out, err := reg.Execute(context.Background(), c.name, mustJSON(t, c.args))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content
	}
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "a", "A")

	if got := run(del("a")); !strings.Contains(got, "not approved") {
		t.Errorf("a refused delete said %q", got)
	}
	if got := run(move("a", "b")); !strings.Contains(got, "not approved") {
		t.Errorf("a refused move said %q", got)
	}
	approve = true
	answer = func() { writeWorktreeFile(t, root, "a", "saved meanwhile") }
	if got := run(del("a")); !strings.Contains(got, "changed before it could go") {
		t.Errorf("a file saved under the dialog: %q", got)
	}
	answer = func() { writeWorktreeFile(t, root, "b", "created meanwhile") }
	if got := run(move("a", "b")); !strings.Contains(got, "already exists") {
		t.Errorf("a name taken under the dialog: %q", got)
	}
	want := map[string]string{"a": "600 saved meanwhile", "b": "600 created meanwhile"}
	if got := treeOf(t, root); !maps.Equal(got, want) {
		t.Errorf("the tree is %q, want %q", got, want)
	}
	if want := `delete_file a "A" ,move_file a "A" b,delete_file a "A" ,move_file a "saved meanwhile" b`; strings.Join(asked, ",") != want {
		t.Errorf("asked %s\nwant %s", strings.Join(asked, ","), want)
	}

	planned := setupTestSuiteEnv(t, "plan")
	planReg := newCoreTestRegistry(t, planned, func(*tools.CoreOptions) {})
	writeWorktreeFile(t, planned.ws.WorktreeRoot, "a", "A")
	for _, c := range []toolCall{del("a"), move("a", "b")} {
		if out, err := planReg.Execute(context.Background(), c.name, mustJSON(t, c.args)); err != nil || !out.IsError || !strings.Contains(out.Content, "plan/read-only") {
			t.Errorf("%s in plan mode: %+v, %v", c.name, out, err)
		}
	}
}

// A file removed outside kode's tools and written again is not the one an
// earlier turn left: a rewind past both does not touch it.
func TestRewindRefusesAFileRemovedOutsideBetweenTurns(t *testing.T) {
	t.Parallel()

	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "a", "A")
	execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
	reg.BeginTurn("s", 1)
	execToolOK(t, reg, "edit_file", edit("a", "A", "B").args)
	if err := os.Remove(filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	reg.BeginTurn("s", 2)
	execToolOK(t, reg, "write_file", write("a", "new").args)
	reg.EndTurn()
	plan, err := reg.PlanRestore("s", 1)
	if err != nil || len(plan.Files) != 1 || plan.Files[0].Restorable || !strings.Contains(plan.Files[0].Reason, "outside kode") {
		t.Errorf("plan %+v, %v; want the one file not restorable", plan, err)
	}
}
