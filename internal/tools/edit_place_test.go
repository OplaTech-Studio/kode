package tools_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// numbered is a file whose lines say their number, with a function at 50.
func numbered() string {
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	copy(lines[49:], []string{"func fifty() error {", "\tif ready {", "\t\treturn nil", "\t}", "\treturn errLate", "}"})
	return strings.Join(lines, "\n") + "\n"
}

// An edit of a file that was not read, or has changed, is refused with the lines
// it is about, and the same edit is made the next time.
func TestARefusedEditShowsTheLinesItIsAbout(t *testing.T) {
	t.Parallel()
	edit := map[string]any{"path": "f", "edits": edits{
		{"old_text": "\t\treturn nil\n\t}\n", "new_text": "\t\treturn errNone\n\t}\n"},
		{"old_text": "line 80\n", "new_text": "line eighty\n"},
	}}
	for name, prepare := range map[string]func(t *testing.T, reg *tools.Registry, root string){
		"never read": func(*testing.T, *tools.Registry, string) {},
		"changed since": func(t *testing.T, reg *tools.Registry, root string) {
			writeWorktreeFile(t, root, "f", "something else")
			execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.FileNotes = func(context.Context, string) string { return "what is known about f" }
			})
			prepare(t, reg, env.ws.WorktreeRoot)
			writeWorktreeFile(t, env.ws.WorktreeRoot, "f", numbered())
			out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, edit))
			if err != nil || !out.IsError {
				t.Fatalf("%+v, %v", out, err)
			}
			for _, want := range []string{"49\tline 49\n", "52\t\t\treturn nil\n", "56\tline 56\n...\n77\tline 77\n", "83\tline 83", "what is known about f"} {
				if !strings.Contains(out.Content, want) {
					t.Errorf("no %q in:\n%s", want, out.Content)
				}
			}
			if strings.Contains(out.Content, "line 40") {
				t.Errorf("more than the places:\n%s", out.Content)
			}
			execToolOK(t, reg, "edit_file", edit)
		})
	}
}

// Without a place to show, or with a file that the agent may not read, the
// refusal says no more than that, and the file still counts as unread.
func TestARefusedEditShowsNothingItCannotPlace(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ path, old string }{
		"not in the file":     {"f", "nothing like it"},
		"all over the file":   {"f", "\t\treturn nothing\n\n}"},
		"a forbidden file":    {"secret.txt", "line 80\n"},
		"more than is shown":  {"f", strings.Join(strings.Split(numbered(), "\n")[5:95], "\n")},
		"a piece of too many": {"f", "line"},
		"one line of seven":   {"f", "completely\nunrelated word\nline 50\nmore nonsense\nand more\nyet more\nlast bit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, reg := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "acceptEdits", DenyPaths: []string{"secret.txt"}})
			writeWorktreeFile(t, env.ws.WorktreeRoot, tc.path, numbered())
			for range 2 {
				out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": tc.path, "old_text": tc.old, "new_text": "x"}))
				if err != nil || !out.IsError || strings.Contains(out.Content, "\t") || !strings.Contains(out.Content, "has to be read first") {
					t.Errorf("%+v, %v", out, err)
				}
			}
		})
	}
}

// What read_file refuses is not asked for before a change: a model went back and forth.
func TestABinaryFileIsNotSentForReading(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "db", "SQLite\x00\n"+numbered())
	for tool, args := range map[string]map[string]any{"edit_file": {"path": "db", "old_text": "line 80\n", "new_text": "x"}, "write_file": {"path": "db", "content": "x"}} {
		out, err := reg.Execute(t.Context(), tool, mustJSON(t, args))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "db: not done, binary file (") || strings.Contains(out.Content, "read first") {
			t.Errorf("%s: %+v, %v", tool, out, err)
		}
	}
}

// An old text that is not in the file is answered with what looks most like it.
func TestAnEditThatDoesNotMatchShowsWhatLooksLikeIt(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "f", numbered())
	execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
	for old, want := range map[string]string{
		"func fifty() error {\n    if ready {\n        return nil": "51\t\tif ready {\n",
		"\treturn errSoon\n}\nline 56":                             "56\tline 56\n",
		"nothing like it":                                          "",
	} {
		out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "f", "old_text": old, "new_text": "x"}))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "old_text not found in file") {
			t.Fatalf("%+v, %v", out, err)
		}
		if !strings.Contains(out.Content, want) || strings.Contains(out.Content, "look most like it") != (want != "") {
			t.Errorf("%q is answered with:\n%s", old, out.Content)
		}
	}
}

// A line that is too long to be shown whole says so, or the model would send the
// piece of it as the old text and leave the rest behind.
func TestARefusedEditMarksALineItCuts(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "one\nvar s = \""+strings.Repeat("a", 2500)+"\"\n")
	out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "f", "old_text": "var s = \"aaa", "new_text": "x"}))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "... [line truncated: 2000 of 2510 bytes shown]") {
		t.Errorf("%+v, %v", out, err)
	}
}

// A write over a file that the agent does not know shows a small one, and the next
// write goes through. Of a large, a binary and a hidden one it says to read it.
func TestARefusedWriteShowsASmallFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		content string
		shown   bool
	}{
		"small":  {"export default 1\n", true},
		"large":  {strings.Repeat("export default 1\n", 1000), false},
		"binary": {"a\x00b", false},
		"empty":  {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "app.js", tc.content)
			call := mustJSON(t, map[string]any{"path": "app.js", "content": "export default 2\n"})
			out, err := reg.Execute(t.Context(), "write_file", call)
			says := "has to be read first"
			if name == "binary" {
				says = "binary file"
			}
			if err != nil || !out.IsError || !strings.Contains(out.Content, says) || strings.Contains(out.Content, "1\texport default 1") != tc.shown {
				t.Fatalf("the first write: %+v, %v", out, err)
			}
			if got, _ := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "app.js")); string(got) != tc.content {
				t.Fatalf("a refused write changed the file to %q", got)
			}
			if out, err = reg.Execute(t.Context(), "write_file", call); err != nil || out.IsError == tc.shown {
				t.Errorf("the second write: %+v, %v", out, err)
			}
		})
	}
}

// Old errors of a file are listed once, and again when they are others.
func TestDiagnosticsAreToldOnce(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	said := "lsp diagnostics (fake: 2 errors, 0 warnings):\n  a:1 x\n  a:2 " + strings.Repeat("y", 400)
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.PostEditDiagnostics = func(context.Context, string, string) (string, int, error) { return said, 2, nil }
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.go", "0\n")
	execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
	edit := func(n int) string {
		return execToolOK(t, reg, "edit_file", map[string]any{"path": "a.go", "old_text": strconv.Itoa(n), "new_text": strconv.Itoa(n + 1)}).Content
	}
	if got := edit(0); !strings.Contains(got, said) {
		t.Errorf("the first edit says %q", got)
	}
	if got := edit(1); strings.Contains(got, "a:1 x") || !strings.Contains(got, "2 errors, 0 warnings), the same as after the last edit of this file") {
		t.Errorf("the second edit says %q", got)
	}
	for n := 2; n < 10; n++ {
		if got := edit(n); strings.Contains(got, "a:1 x") {
			t.Errorf("edit %d lists them again", n+1)
		}
	}
	if got := edit(10); !strings.Contains(got, said) {
		t.Errorf("they are not listed again after a while: %q", got)
	}
	said += "\n  a:3 z"
	if got := edit(11); !strings.Contains(got, said) {
		t.Errorf("an edit with a new error says %q", got)
	}
}

// The rules of a directory do not push out the output that brought them, nor are they cut.
func TestRulesComeBehindTheWholeOutput(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	line, printed, rules := strings.Repeat("x", 100), strings.Repeat(strings.Repeat("x", 100)+"\n", 200)+"the last line\n", "the first rule\n"+strings.Repeat(strings.Repeat("r", 100)+"\n", 150)+"the last rule"
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SubdirRules = func(context.Context, string) string { return rules }
		prints(o, printed)
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "sub/a.go", printed)
	out := execToolOK(t, reg, "bash", map[string]any{"command": "cat sub/a.go"}).Content
	at := 0
	for _, want := range []string{line, "the last line", "the first rule", "the last rule"} {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("no %.20q in order in %d bytes:\n%.300s\n...\n%s", want, len(out), out, out[max(0, len(out)-300):])
		}
		at += i
	}
}

// prints has every command print text, without running it.
func prints(o *tools.CoreOptions, text string) {
	o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
	o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
		return procgroup.Result{Stdout: []byte(text)}, nil
	}
}

// A command that shows a file and prints a long log of something else is a log.
func TestALogBesideAFileIsCut(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a line of thirty bytes or so..\n", 600)
	log := "a line of thirty bytes or so..\n" + strings.Repeat("something is made now\n", 900)
	for printed, cut := range map[string]bool{log: true, long: false} {
		env := setupTestSuiteEnv(t, "auto")
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { prints(o, printed) })
		writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", long)
		if out := execToolOK(t, reg, "bash", map[string]any{"command": "head -1 a.txt; cat a.txt"}).Content; strings.Contains(out, "[output truncated:") != cut {
			t.Errorf("cut is not %v in %d bytes", cut, len(out))
		}
	}
}
