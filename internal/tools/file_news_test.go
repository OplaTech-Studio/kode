package tools_test

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// newsRig is a project in which files change, each time at another moment.
type newsRig struct {
	t      *testing.T
	env    *testSuiteEnv
	reg    *tools.Registry
	moment time.Time
	// run stands for what a command does.
	run    func(command string)
	prints string // by every command
	// onPath are the programs that are installed.
	onPath []string
}

func newNewsRig(t *testing.T, mut func(*testSuiteEnv)) *newsRig {
	t.Helper()
	r := &newsRig{t: t, env: setupTestSuiteEnv(t, "bypassPermissions"), moment: time.Now().Add(-time.Hour)}
	if mut != nil {
		mut(r.env)
	}
	r.reg = newCoreTestRegistry(t, r.env, func(opts *tools.CoreOptions) {
		opts.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if r.run != nil {
				r.run(strings.Join(append([]string{spec.Path}, spec.Args...), " "))
			}
			return procgroup.Result{Stdout: []byte(r.prints)}, nil
		}
		opts.LookPath = func(program string) (string, error) {
			if !slices.Contains(r.onPath, program) {
				return "", fs.ErrNotExist
			}
			return "/usr/bin/" + program, nil
		}
	})
	return r
}

func (r *newsRig) path(name string) string { return filepath.Join(r.env.ws.WorktreeRoot, name) }

// save writes a file as an editor does.
func (r *newsRig) save(name, content string) {
	r.t.Helper()
	r.moment = r.moment.Add(time.Second)
	writeWorktreeFile(r.t, r.env.ws.WorktreeRoot, name, content)
	if err := os.Chtimes(r.path(name), r.moment, r.moment); err != nil {
		r.t.Fatal(err)
	}
}

func (r *newsRig) call(ctx context.Context, tool string, args map[string]any) string {
	r.t.Helper()
	out, err := r.reg.Execute(ctx, tool, mustJSON(r.t, args))
	if err != nil || out.IsError {
		r.t.Fatalf("%s %v: %v %s", tool, args, err, out.Content)
	}
	return out.Content
}

func (r *newsRig) read(name string) {
	r.t.Helper()
	r.call(r.t.Context(), "read_file", map[string]any{"path": name})
}

// news are the lines about files that the model gets with the message said.
func (r *newsRig) news(said string) string {
	r.t.Helper()
	block, files := r.reg.FileNews(r.t.Context(), said)
	if (block == "") != (len(files) == 0) {
		r.t.Errorf("the user reads of %q, and the model gets %q", files, block)
	}
	if block == "" {
		return ""
	}
	inside, opened := strings.CutPrefix(block, "<files_changed>\n[kode: ")
	inside, closed := strings.CutSuffix(inside, "\n</files_changed>")
	_, lines, _ := strings.Cut(inside, "\n")
	if !opened || !closed {
		r.t.Fatalf("the block is %q", block)
	}
	return lines
}

func (r *newsRig) expect(when, said, want string) {
	r.t.Helper()
	if got := r.news(said); got != want {
		r.t.Errorf("%s: %q, want %q", when, got, want)
	}
}

func countedLines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		_, _ = fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

// book is a notebook with cells as "id|source|output", the id "" for a format without ids.
func book(cells ...string) string {
	var out []string
	for i, c := range cells {
		part := strings.Split(c, "|")
		id := ""
		if part[0] != "" {
			id = fmt.Sprintf(`"id":%q,`, part[0])
		}
		out = append(out, fmt.Sprintf(`{"cell_type":"code",%s"execution_count":%d,"source":[%q],"outputs":[{"text":[%q]}]}`, id, i, part[1], part[2]))
	}
	return `{"cells":[` + strings.Join(out, ",") + `],"nbformat":4,"nbformat_minor":5}`
}

func TestFileNewsSaysWhereAFileHasChanged(t *testing.T) {
	t.Parallel()
	text := countedLines(1, 30)
	with := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(text) }
	lab := book("a|x = 1|1", "b|y = 2|2", "c|z = 3|3")
	for name, tc := range map[string]struct{ file, was, now, want string }{
		"lines":                {"a.txt", text, with("line 5\n", "five\n", "line 12\nline 13\n", "12\n13\n"), "a.txt: changed lines 5, 12-13"},
		"one line":             {"a.txt", text, with("line 5\n", "five\n"), "a.txt: changed line 5"},
		"new and gone":         {"a.txt", text, with("line 5\n", "line 5\nnew\n", "line 20\nline 21\n", ""), "a.txt: new line 6; lines gone after line 20"},
		"at the end":           {"a.txt", text, text + "more\nand more\n", "a.txt: new lines from line 31 on"},
		"nearly all":           {"a.txt", text, strings.ReplaceAll(text, "line", "row"), "a.txt: changed in most of its lines"},
		"many places":          {"a.txt", countedLines(1, 90), strings.ReplaceAll(countedLines(1, 90), "5\n", "five\n"), "a.txt: changed lines 5, 15, 25, 35, 45, 55, 65, 75 and 1 more"},
		"only the line ends":   {"a.txt", text, strings.ReplaceAll(text, "\n", "\r\n"), ""},
		"emptied":              {"a.txt", text, "", "a.txt: changed"},
		"too many lines":       {"a.txt", strings.Repeat("x\n", 20001), strings.Repeat("x\n", 20000) + "y\n", "a.txt: changed"},
		"grown over the limit": {"a.txt", text, text + strings.Repeat("x", 1<<20), "a.txt: changed"},
		"saved as it was":      {"a.txt", text, text, ""},
		"a cell":               {"lab.ipynb", lab, book("a|x = 1|1", "b|y = 5|2", "c|z = 3|3"), "lab.ipynb: changed cell 2 (id b)"},
		"cells come and go":    {"lab.ipynb", lab, book("a|x = 1|1", "n|new|", "c|z = 3|4"), "lab.ipynb: new cell 2 (id n); other output of cell 3 (id c); deleted, by the numbers of before, cell 2 (id b)"},
		"cells moved":          {"lab.ipynb", lab, book("b|y = 2|2", "a|x = 1|1", "c|z = 3|3"), "lab.ipynb: cells in another order"},
		"only run again":       {"lab.ipynb", lab, strings.ReplaceAll(lab, `"execution_count":`, `"execution_count":4`), ""},
		"a notebook that broke": {
			"lab.ipynb", lab, lab[:40], "lab.ipynb: changed",
		},
		"cells without ids": {
			"lab.ipynb", book("|a|", "|b|", "|c|", "|d|", "|e|"), book("|a|", "|new|", "|b|", "|C|", "|e|9"),
			"lab.ipynb: changed cell 4; new cell 2; other output of cell 5; deleted, by the numbers of before, cell 4",
		},
		"no cells at first": {"lab.ipynb", `{"cells":[],"nbformat":4}`, book("|a|"), "lab.ipynb: new cell 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.save(tc.file, tc.was)
			r.read(tc.file)
			r.expect("nothing changed", "go on", "")
			r.save(tc.file, tc.now)
			r.expect("changed", "go on", tc.want)
			r.expect("told already", "go on", "")
			if tc.want != "" {
				r.save(tc.file, tc.was)
				r.expect("taken back", "go on", tc.file+": again as it was before")
			}
			r.save(tc.file, tc.now)
			r.read(tc.file)
			r.expect("read since", "go on", "")
		})
	}
}

func TestFileNewsOfFilesThatGoOrAreReplaced(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("a.txt", "one\ntwo\n")
	r.read("a.txt")
	r.save("a.txt.new", "one\nTWO\n")
	if err := os.Rename(r.path("a.txt.new"), r.path("a.txt")); err != nil {
		t.Fatal(err)
	}
	r.expect("saved by a rename", "", "a.txt: changed line 2")
	if err := os.Remove(r.path("a.txt")); err != nil {
		t.Fatal(err)
	}
	r.expect("removed", "", "a.txt: deleted")
	r.expect("still gone", "", "")
	r.save("a.txt", "one\nTWO\n")
	r.expect("back", "", "a.txt: changed line 2")
}

// A log is different at every look, and so is what a build writes.
func TestAFileThatChangesAllTheTimeIsNotToldEveryTime(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		now  func(i int) string
		most int
	}{
		"a log":                {func(i int) string { return countedLines(1, 10+7*i) }, 1},
		"a log over the limit": {func(i int) string { return countedLines(1, 10) + strings.Repeat("x\n", i*300_000) }, 1},
		"a line that counts":   {func(i int) string { return strings.Replace(countedLines(1, 30), "line 7\n", fmt.Sprint(i, "\n"), 1) }, 1},
		"a build":              {func(i int) string { return strings.ReplaceAll(countedLines(1, 30+i), "line", fmt.Sprint(i)) }, 1},
		"another line each time": {func(i int) string {
			return strings.Replace(countedLines(1, 30), fmt.Sprintf("line %d\n", 10+i), "x\n", 1)
		}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.save("out.log", tc.now(0))
			r.read("out.log")
			told := 0
			for i := range 6 {
				r.save("out.log", tc.now(i+1))
				if r.news("go on") != "" {
					told++
				}
			}
			if told != tc.most {
				t.Errorf("told %d times, want %d", told, tc.most)
			}
		})
	}
}

func TestWhatKodeChangesItselfIsNoNews(t *testing.T) {
	t.Parallel()
	const was, now = "one\ntwo\n", "one\nkode\n"
	bash := func(r *newsRig) { r.call(t.Context(), "bash", map[string]any{"command": "make fmt"}) }
	edit := func(ctx context.Context, r *newsRig) {
		r.call(ctx, "read_file", map[string]any{"path": "a.txt"})
		r.call(ctx, "edit_file", map[string]any{"path": "a.txt", "old_text": "two", "new_text": "kode"})
	}
	writes := func(name, content string) func(r *newsRig) {
		return func(r *newsRig) {
			r.run = func(string) { writeWorktreeFile(t, r.env.ws.WorktreeRoot, name, content) }
		}
	}
	for name, tc := range map[string]struct {
		do   func(r *newsRig)
		want string
	}{
		"an edit":    {func(r *newsRig) { edit(t.Context(), r) }, ""},
		"a deletion": {func(r *newsRig) { r.call(t.Context(), "delete_file", map[string]any{"path": "a.txt"}) }, ""},
		"an edit whose hook formats it and another file": {func(r *newsRig) {
			r.run = func(command string) {
				if strings.Contains(command, "fmt") {
					writeWorktreeFile(t, r.env.ws.WorktreeRoot, "a.txt", "one\nformatted\n")
					writeWorktreeFile(t, r.env.ws.WorktreeRoot, "b.txt", "one\nformatted\n")
				}
			}
			edit(t.Context(), r)
		}, ""},
		"an edit by a sub-agent": {func(r *newsRig) {
			edit(tools.BindSubagentScope(t.Context(), agent.SubagentScope{Name: "helper", IsSubagent: true, Authorizer: r.env.authorizer}), r)
		}, ""},
		"a deletion by a sub-agent": {func(r *newsRig) {
			ctx := tools.BindSubagentScope(t.Context(), agent.SubagentScope{Name: "helper", IsSubagent: true, Authorizer: r.env.authorizer})
			r.call(ctx, "delete_file", map[string]any{"path": "a.txt"})
		}, ""},
		"a command": {func(r *newsRig) { writes("a.txt", now)(r); bash(r) }, ""},
		"a command that deletes": {func(r *newsRig) {
			r.run = func(string) { _ = os.Remove(r.path("a.txt")) }
			bash(r)
		}, ""},
		"somebody else, then a command": {func(r *newsRig) {
			r.save("a.txt", "ONE\ntwo\n")
			writes("a.txt", "ONE\nkode\n")(r)
			bash(r)
		}, "a.txt: changed lines 1-2"},
		"the user, while a long command runs": {func(r *newsRig) {
			r.run = func(string) {
				writeWorktreeFile(t, r.env.ws.WorktreeRoot, "a.txt", now)
				if later := time.Now().Add(time.Minute); os.Chtimes(r.path("a.txt"), later, later) != nil {
					t.Error("no time set")
				}
			}
			bash(r)
		}, "a.txt: changed line 2"},
		"a command of the user": {func(r *newsRig) {
			writes("a.txt", now)(r)
			if _, err := r.reg.RunUserCommand(t.Context(), "make fmt"); err != nil {
				t.Error(err)
			}
		}, "a.txt: changed line 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, func(env *testSuiteEnv) {
				env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "fmt", Glob: "*.txt", Command: []string{"fmt", "{file}"}}}
			})
			for _, name := range []string{"a.txt", "b.txt"} {
				r.save(name, was)
				r.read(name)
			}
			tc.do(r)
			r.expect("afterwards", "", tc.want)
			if tc.want == "" && !strings.Contains(name, "delet") {
				r.save("a.txt", "three\n")
				if got := r.news(""); !strings.HasPrefix(got, "a.txt: ") {
					t.Errorf("the next change is %q", got)
				}
			}
		})
	}
}

// What the user names counts from then on, and nothing that the agent may not read.
func TestFileNewsOfFilesThatTheUserNames(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		said string
		file string
		told bool
	}{
		"in a sentence":     {"please look at docs/plan.md, and tell me", "docs/plan.md", true},
		"with a line":       {"why does `lab.py:12` fail?", "lab.py", true},
		"with blanks":       {`mở "Bài 3 tối ưu.ipynb" giúp tôi`, "Bài 3 tối ưu.ipynb", true},
		"by a mention":      {"what is in @photo.bin", "photo.bin", true},
		"at the end":        {"(see ./docs/plan.md).", "docs/plan.md", true},
		"by an absolute":    {"ROOT/docs/plan.md is new", "docs/plan.md", true},
		"denied":            {"my key is in secret/key.txt", "secret/key.txt", false},
		"in kode's home":    {"see ../home/.kode/.env", "../home/.kode/.env", false},
		"outside":           {"see ../notes.txt", "../notes.txt", false},
		"only a word of it": {"the plan of the docs", "docs/plan.md", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, func(env *testSuiteEnv) {
				perm := config.PermissionsConfig{DefaultMode: "acceptEdits", DenyPaths: []string{"secret/"}}
				env.cfg.Permissions = perm
				auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: perm, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true})
				if err != nil {
					t.Fatal(err)
				}
				env.authorizer = auth
			})
			r.save(tc.file, "one\n")
			r.expect("when it is named", strings.ReplaceAll(tc.said, "ROOT", r.env.ws.WorktreeRoot), "")
			r.save(tc.file, "two\nthree\n")
			if got := r.news(""); (got != "") != tc.told {
				t.Errorf("after the change the model hears %q", got)
			}
			if r.env.tracker.Seen(r.path(tc.file)) {
				t.Error("the file counts as read, so the agent could change it unseen")
			}
		})
	}
}

// A file that the agent has read may become one that it may not read, or lead to one.
func TestFileNewsNeverLooksWhereTheAgentMayNot(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("a.txt", "one\n")
	r.read("a.txt")
	if err := os.Remove(r.path("a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r.env.ws.HomeDir, ".env"), r.path("a.txt")); err != nil {
		t.Fatal(err)
	}
	r.expect("a link to the key", "see a.txt", "")
}

func TestFileNewsOfManyFilesNamesTheNewestAndCountsTheRest(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	for _, version := range []string{"one\n", "two\n"} {
		for i := range 8 {
			r.save(fmt.Sprintf("f%d.txt", i), version)
			if version == "one\n" {
				r.read(fmt.Sprintf("f%d.txt", i))
			}
		}
	}
	r.expect("all of them", "", "f7.txt: changed line 1\nf6.txt: changed line 1\nf5.txt: changed line 1\nf4.txt: changed line 1\nf3.txt: changed line 1\nand 3 more files")
	r.expect("told already", "", "")
}

func TestFileNewsAfterTheConversationWentBack(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("a.txt", "one\n")
	r.save("b.txt", "one\n")
	r.read("a.txt")
	before := r.env.tracker.Snapshot()
	r.read("b.txt")
	r.save("a.txt", "two\n")
	r.expect("changed", "", "a.txt: changed line 1")
	r.env.tracker.Restore(before)
	r.save("b.txt", "two\n")
	r.expect("the message that told it is gone, and the read of b.txt", "", "a.txt: changed line 1")
}

func TestFileNewsOfAConversationThatIsResumed(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("gone.txt", "one\n")
	for _, name := range []string{"read.txt", "named.txt", "quiet.txt", "other.txt"} {
		r.save(name, "one\n")
	}
	r.read("other.txt")
	saved := r.moment.Add(time.Second / 2)
	calls := func(tool string, paths ...string) (out []llm.ToolCall) {
		for _, p := range paths {
			out = append(out, llm.ToolCall{Name: tool, Arguments: string(mustJSON(t, map[string]string{"path": p}))})
		}
		return out
	}
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "look at named.txt"},
		{Role: llm.RoleAssistant, ToolCalls: append(calls("read_file", "read.txt", "gone.txt", "../outside.txt"), calls("write_file", "quiet.txt")...)},
	}
	if err := os.Remove(r.path("gone.txt")); err != nil {
		t.Fatal(err)
	}
	r.reg.KnowFrom(history, saved)
	r.save("named.txt", "two\n")
	r.save("read.txt", "two\n")
	r.save("other.txt", "two\n")
	r.expect("changed in between", "", "read.txt: changed\nnamed.txt: changed")
	r.save("quiet.txt", "one\ntwo\n")
	r.expect("changed since", "", "quiet.txt: new lines from line 2 on")
	if r.env.tracker.Seen(r.path("read.txt")) || r.env.tracker.Seen(r.path("other.txt")) {
		t.Error("a file counts as read that this process has not shown")
	}
	r.reg.KnowFrom(history, time.Time{})
	r.save("read.txt", "three\n")
	r.expect("files of another machine", "", "")
}
