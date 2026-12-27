package tools_test

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func newEdgeRegistry(t *testing.T) (*testSuiteEnv, *tools.Registry) {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	return env, newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
}

// read_file sends the model to grep for the rest of a long line, so grep shows
// the part that matched.
func TestGrepShowsTheMatchInALongLine(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	e := strings.Repeat("\u1ebf", 2000) // three bytes each
	for name, line := range map[string]string{
		"start.txt":  "needle=1 " + e,
		"middle.txt": e + "needle=2" + e,
		"end.txt":    e + "needle=3",
		"edge.txt":   strings.Repeat("a", 297) + "needle=4" + e,
		"huge.txt":   "begin " + strings.Repeat("b", 1000) + "needle=5",
	} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, line+"\n")
	}
	out := execToolOK(t, reg, "grep", map[string]any{"pattern": `needle=\d`})
	if !utf8.ValidString(out.Content) {
		t.Errorf("the output is not valid UTF-8: %q", out.Content)
	}
	for _, want := range []string{"start.txt\n1:needle=1 ", "needle=2", "needle=3", "needle=4", "needle=5"} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("grep does not show %q:\n%s", want, out.Content)
		}
	}
	for line := range strings.SplitSeq(out.Content, "\n") {
		if len(line) > 350 {
			t.Errorf("a line of %d bytes: %.80s", len(line), line)
		}
	}
	whole := execToolOK(t, reg, "grep", map[string]any{"pattern": "begin.*"})
	if !strings.Contains(whole.Content, "huge.txt\n1:begin bbb") {
		t.Errorf("a match longer than the excerpt is not shown from its start:\n%s", whole.Content)
	}
}

func TestShellRiskLabelIsValidUTF8(t *testing.T) {
	t.Parallel()
	_, reg := newEdgeRegistry(t)
	_, label := reg.Risk("bash", mustJSON(t, map[string]any{"command": "echo a" + strings.Repeat("\u1ebf", 60)}))
	if !utf8.ValidString(label) {
		t.Errorf("label = %q", label)
	}
}

func TestFileWithTheLongestNameIsEdited(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	name := strings.Repeat("n", 252) + ".md"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "docs/"+name, "one\n")
	execToolOK(t, reg, "read_file", map[string]any{"path": "docs/" + name})
	execToolOK(t, reg, "edit_file", map[string]any{"path": "docs/" + name, "old_text": "one", "new_text": "two"})
}

// A model that read only the first lines learns that it replaced all of them.
func TestWriteFileReportsHowManyLinesItReplaced(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "big.txt", strings.Repeat("line\n", 600))
	execToolOK(t, reg, "read_file", map[string]any{"path": "big.txt"})
	out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "big.txt", "content": "short\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file: %v %s", err, out.Content)
	}
	if out.Content != "updated big.txt (+1 -600 lines)" {
		t.Errorf("write_file says %q", out.Content)
	}
}
