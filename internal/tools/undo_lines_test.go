package tools_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Somebody else, such as the user or another kode, goes on with a file that kode has changed. A
// rewind takes out the lines of kode and leaves theirs, or it leaves the file alone.
func TestARewindLeavesTheLinesOfOthers(t *testing.T) {
	t.Parallel()
	const before = "1\n2\n3\n4\n5\n6\n"
	for name, tc := range map[string]struct {
		written []string // by kode, one turn each
		now     string
		want    string // "" for a file that is left alone
	}{
		"in another place":          {[]string{"1\n2 kode\n3\n4\n5\n6\n"}, "1\n2 kode\n3\n4\n5 user\n6\n", "1\n2\n3\n4\n5 user\n6\n"},
		"at both ends":              {[]string{"1\n2\n3\n3a\n4\n5\n6\n"}, "0\n1\n2\n3\n3a\n4\n5\n6\n7\n", "0\n1\n2\n3\n4\n5\n6\n7\n"},
		"after two turns":           {[]string{"1 kode\n2\n3\n4\n5\n6\n", "1 kode\n2\n4\n5\n6\n"}, "1 kode\n2\n4\n5\n6 user\n", "1\n2\n3\n4\n5\n6 user\n"},
		"without the last newline":  {[]string{"1\n2\n3\n4\n6"}, "1 user\n2\n3\n4\n6", "1 user\n2\n3\n4\n5\n6\n"},
		"in the same line":          {[]string{"1\n2 kode\n3\n4\n5\n6\n"}, "1\n2 user\n3\n4\n5\n6\n", ""},
		"in the line behind":        {[]string{"1\n2 kode\n3\n4\n5\n6\n"}, "1\n2 kode\n3 user\n4\n5\n6\n", ""},
		"behind what was the end":   {[]string{"1\n2\n3\n4\n5\n6"}, "1\n2\n3\n4\n5\n6\n7\n", ""},
		"with what is no text":      {[]string{"1\n2 kode\n3\n4\n5\n6\n"}, "1\n2 kode\n3\n4\n5\n6\x00\n", ""},
		"all of it, and it is gone": {[]string{"kode\n"}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			const sess = "undo-lines"
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", before)
			for i, content := range tc.written {
				writeInTurn(t, reg, sess, i+1, "a.txt", content)
			}
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", tc.now)
			plan, err := reg.PlanRestore(sess, 1)
			if err != nil || len(plan.Files) != 1 || plan.Files[0].Restorable != (tc.want != "") || plan.Files[0].Keeps != (tc.want != "") {
				t.Fatalf("plan = %+v, %v", plan.Files, err)
			}
			if _, err := reg.ExecuteRestore(t.Context(), plan, true); err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = tc.now
			}
			if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); string(got) != want {
				t.Errorf("a.txt = %q, %v, want %q", got, err, want)
			}
		})
	}
}

// Going back step by step finds the lines of others again after each step.
func TestARewindLeavesTheLinesOfOthersStepByStep(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	const sess = "undo-steps"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "1\n2\n3\n4\n5\n6\n")
	writeInTurn(t, reg, sess, 1, "a.txt", "1 kode\n2\n3\n4\n5\n6\n")
	writeInTurn(t, reg, sess, 2, "a.txt", "1 kode\n2\n3 kode\n4\n5\n6\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "1 kode\n2\n3 kode\n4\n5\n6 user\n")
	for _, step := range []struct {
		turn int
		want string
	}{{2, "1 kode\n2\n3\n4\n5\n6 user\n"}, {1, "1\n2\n3\n4\n5\n6 user\n"}} {
		plan, err := reg.PlanRestore(sess, step.turn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reg.ExecuteRestore(t.Context(), plan, false); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); string(got) != step.want {
			t.Errorf("before turn %d a.txt = %q, want %q", step.turn, got, step.want)
		}
	}
}
