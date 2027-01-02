package tools_test

import (
	"context"
	"errors"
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
	"github.com/OplaTech-Studio/kode/internal/ui"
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
	// meanwhile is done once while kode waits for an editor.
	meanwhile func()
	closed    bool // a command without network cannot listen anywhere
	// asked are the questions before a file is written, each of which is answered with yes.
	asked []ui.EditPrompt
	// onPath are the programs that are installed.
	onPath  []string
	options func(*tools.CoreOptions)
}

func newNewsRig(t *testing.T, mut func(*testSuiteEnv)) *newsRig {
	t.Helper()
	r := &newsRig{t: t, env: setupTestSuiteEnv(t, "bypassPermissions"), moment: time.Now().Add(-time.Hour)}
	if mut != nil {
		mut(r.env)
	}
	r.start()
	return r
}

// start begins kode in the project, as it does again for a conversation that goes on.
func (r *newsRig) start() {
	r.t.Helper()
	r.env.tracker = tools.NewReadTracker()
	r.reg = newCoreTestRegistry(r.t, r.env, func(opts *tools.CoreOptions) {
		opts.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(r.env.ws.ProjectStateDir, "checkpoints")})
		opts.SandboxStatus.Listens = func(context.Context) bool { return !r.closed }
		opts.SessionID = func() string { return "01950000-0000-7000-8000-00000000000a" }
		opts.Approver = &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
			r.asked = append(r.asked, req)
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
		opts.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if r.run != nil {
				r.run(strings.Join(append([]string{spec.Path}, spec.Args...), " "))
			}
			return procgroup.Result{Stdout: []byte(r.prints)}, nil
		}
		opts.Sleep = func(time.Duration) {
			if do := r.meanwhile; do != nil {
				r.meanwhile = nil
				do()
			}
		}
		opts.LookPath = func(program string) (string, error) {
			if !slices.Contains(r.onPath, program) {
				return "", fs.ErrNotExist
			}
			return "/usr/bin/" + program, nil
		}
		if r.options != nil {
			r.options(opts)
		}
	})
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
	if shown := strings.Join(files, "; "); strings.Contains(shown, "(id ") || strings.Contains(shown, "you look") {
		r.t.Errorf("the user reads what is meant for the model: %q", shown)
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
		"lines":                 {"a.txt", text, with("line 5\n", "five\n", "line 12\nline 13\n", "12\n13\n"), "a.txt: changed lines 5, 12-13"},
		"one line":              {"a.txt", text, with("line 5\n", "five\n"), "a.txt: changed line 5"},
		"new and gone":          {"a.txt", text, with("line 5\n", "line 5\nnew\n", "line 20\nline 21\n", ""), "a.txt: new line 6; 2 lines gone after line 20"},
		"cut to one other line": {"a.txt", text, "one\n", "a.txt: changed line 1; 29 lines gone after line 1"},
		"two lines made one":    {"a.txt", "1\n2\n3\n4\n5\n", "1\n2\n3 and 4\n5\n", "a.txt: changed line 3; 1 line gone after line 3"},
		"half of it gone":       {"a.txt", countedLines(1, 90), strings.ReplaceAll(countedLines(1, 30), "line", "row"), "a.txt: changed in most of its lines; 60 lines fewer than before"},
		"at the end":            {"a.txt", text, text + "more\nand more\n", "a.txt: new lines from line 31 on"},
		"nearly all":            {"a.txt", text, strings.ReplaceAll(text, "line", "row"), "a.txt: changed in most of its lines"},
		"many places":           {"a.txt", countedLines(1, 90), strings.ReplaceAll(countedLines(1, 90), "5\n", "five\n"), "a.txt: changed lines 5, 15, 25, 35, 45, 55, 65, 75 and 1 more"},
		"only the line ends":    {"a.txt", text, strings.ReplaceAll(text, "\n", "\r\n"), ""},
		"emptied":               {"a.txt", text, "", "a.txt: emptied"},
		"too many lines":        {"a.txt", strings.Repeat("x\n", 20001), strings.Repeat("x\n", 20000) + "y\n", "a.txt: changed"},
		"grown over the limit":  {"a.txt", text, text + strings.Repeat("x", 1<<20), "a.txt: changed"},
		"saved as it was":       {"a.txt", text, text, ""},
		"a cell":                {"lab.ipynb", lab, book("a|x = 1|1", "b|y = 5|2", "c|z = 3|3"), "lab.ipynb: changed cell 2 (id b)"},
		"cells come and go":     {"lab.ipynb", lab, book("a|x = 1|1", "n|new|", "c|z = 3|4"), "lab.ipynb: new cell 2 (id n); other output of cell 3 (id c); deleted, by the numbers of before, cell 2 (id b)"},
		"cells moved":           {"lab.ipynb", lab, book("b|y = 2|2", "a|x = 1|1", "c|z = 3|3"), "lab.ipynb: cells in another order"},
		"only run again":        {"lab.ipynb", lab, strings.ReplaceAll(lab, `"execution_count":`, `"execution_count":4`), ""},
		"a notebook that broke": {
			"lab.ipynb", lab, lab[:40], "lab.ipynb: changed",
		},
		"cells without ids": {
			"lab.ipynb", book("|a|", "|b|", "|c|", "|d|", "|e|"), book("|a|", "|new|", "|b|", "|C|", "|e|9"),
			"lab.ipynb: changed cell 4; new cell 2; other output of cell 5; deleted, by the numbers of before, cell 4",
		},
		"a cell in euporie": { // another order of the keys, and more of them
			"lab.ipynb", `{"cells":[{"cell_type":"markdown","id":"a1","metadata":{},"source":["# GD"]},{"cell_type":"code","id":"b2","metadata":{},"execution_count":null,"outputs":[],"source":["w = 4.0\n","eta = 0.1"]}],"metadata":{"kernelspec":{"display_name":"Python 3","language":"python","name":"python3"}},"nbformat":4,"nbformat_minor":5}`,
			euporieLab, "lab.ipynb: changed cell 2 (id b2)",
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
				if r.news("go on") == "" {
					t.Error("that it was taken back is not told")
				}
			}
			r.save(tc.file, tc.now)
			if strings.Count(tc.now, "\n") > 200 { // more than read_file shows at once
				return
			}
			r.read(tc.file)
			r.expect("read since", "go on", "")
		})
	}
}

// euporieLab is as euporie 2.10 saves a notebook.
const euporieLab = `{
 "cells": [
  {"cell_type": "markdown", "execution_count": 0, "id": "a1", "metadata": {}, "source": ["# GD"]},
  {"cell_type": "code", "execution_count": null, "id": "b2", "metadata": {"jupyter": {"source_hidden": false}}, "outputs": [], "source": ["w = 4.0 # moi\n", "eta = 0.1"]}
 ],
 "metadata": {
  "kernelspec": {"display_name": "Python 3 (ipykernel)", "language": "python", "name": "python3"},
  "language_info": {"codemirror_mode": {"name": "ipython", "version": 3}, "name": "python", "version": "3.12.16"},
  "widgets": {"application/vnd.jupyter.widget-state+json": {"state": {}, "version_major": 2, "version_minor": 0}}
 },
 "nbformat": 4,
 "nbformat_minor": 5
}
`

// euporie empties the file, checks what it is about to write, and writes it up to three seconds
// later. Who reads in between finds no notebook.
func TestANotebookThatIsBeingSavedIsReadWhenItIsThere(t *testing.T) {
	t.Parallel()
	saving := func(r *newsRig) {
		writeWorktreeFile(r.t, r.env.ws.WorktreeRoot, "lab.ipynb", "")
		if emptied := time.Now().Add(-3 * time.Second); os.Chtimes(r.path("lab.ipynb"), emptied, emptied) != nil {
			r.t.Error("the file has no older time")
		}
		r.meanwhile = func() { writeWorktreeFile(r.t, r.env.ws.WorktreeRoot, "lab.ipynb", euporieLab) }
	}
	for name, look := range map[string]func(r *newsRig) string{
		"the next message": func(r *newsRig) string { return r.news("and now?") },
		"read_file":        func(r *newsRig) string { return r.call(t.Context(), "read_file", map[string]any{"path": "lab.ipynb"}) },
		"a mention":        func(r *newsRig) string { return r.reg.ExpandMentions(t.Context(), "see @lab.ipynb").Prompt },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.save("lab.ipynb", strings.Replace(euporieLab, " # moi", "", 1))
			r.read("lab.ipynb")
			saving(r)
			if got := look(r); !strings.Contains(got, "changed cell 2 (id b2)") && !strings.Contains(got, "w = 4.0 # moi") {
				t.Errorf("it shows %q", got)
			}
		})
	}
	r := newNewsRig(t, nil)
	r.save("lab.ipynb", euporieLab)
	r.read("lab.ipynb")
	writeWorktreeFile(t, r.env.ws.WorktreeRoot, "lab.ipynb", "")
	r.expect("nobody writes it", "", "lab.ipynb: emptied")
}

// The user types a name in other cases, or with other bytes for its accents, or through a
// link. It is one file, and what kode does to it under one name is no news under another.
func TestAFileIsKnownOnceHoweverItIsSpelled(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file, other string
		link        func(old, new string) error
	}{
		"other cases":   {"README.md", "readme.md", os.Link},
		"other accents": {"B\u00e0i 1.md", "Ba\u0300i 1.md", os.Link},
		"a link":        {"notes.md", "link.md", os.Symlink},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.save(tc.file, "one\ntwo\n")
			// On a volume that takes the two names for one the other is there already.
			if err := tc.link(r.path(tc.file), r.path(tc.other)); err != nil && !errors.Is(err, fs.ErrExist) {
				t.Fatal(err)
			}
			r.expect("when it is named", "see "+tc.other, "")
			r.read(tc.file)
			r.save(tc.file, "one\nTWO\n")
			if got := r.news(""); strings.Count(got, "changed line 2") != 1 || strings.Contains(got, "\n") {
				t.Errorf("one change is told as %q", got)
			}
			r.read(tc.file)
			r.run = func(string) { writeWorktreeFile(t, r.env.ws.WorktreeRoot, tc.file, "formatted\n") }
			r.call(t.Context(), "bash", map[string]any{"command": "make fmt"})
			r.expect("a command of kode", "", "")
			if name == "a link" { // an edit replaces the file, and takes a hard link apart
				r.run = nil
				r.read(tc.file)
				r.call(t.Context(), "edit_file", map[string]any{"path": tc.file, "old_text": "formatted", "new_text": "edited"})
				r.expect("an edit of kode", "", "")
			}
		})
	}
}

// Who looks at a part of a file has not seen what others changed in the rest.
func TestAPartialLookSwallowsNoNews(t *testing.T) {
	t.Parallel()
	was := countedLines(1, 30)
	now := strings.NewReplacer("line 5\n", "five\n", "line 25\n", "twenty-five\n").Replace(was)
	edit := func(r *newsRig) (tools.CallOutput, error) {
		return r.reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "a.txt", "old_text": "five\nline 6", "new_text": "5\n6\nsix"}))
	}
	for name, tc := range map[string]struct {
		look func(r *newsRig)
		want string
	}{
		"a few lines read": {func(r *newsRig) {
			r.call(t.Context(), "read_file", map[string]any{"path": "a.txt", "start_line": 1, "end_line": 10})
		}, "a.txt: changed lines 5, 25"},
		"one line found": {func(r *newsRig) {
			r.prints = "5:five\n"
			r.call(t.Context(), "bash", map[string]any{"command": "grep -n five a.txt"})
		}, "a.txt: changed lines 5, 25"},
		"some lines mentioned": {func(r *newsRig) { r.reg.ExpandMentions(t.Context(), "see @a.txt#L1-3") }, "a.txt: changed lines 5, 25"},
		"an edit that was refused and sent again": {func(r *newsRig) {
			if out, err := edit(r); err != nil || !out.IsError || !strings.Contains(out.Content, "five") {
				t.Errorf("the first edit: %v %s", err, out.Content)
			}
			if out, err := edit(r); err != nil || out.IsError {
				t.Errorf("the second edit: %v %s", err, out.Content)
			}
		}, "a.txt: changed line 26"},
		"all of it read": {func(r *newsRig) { r.read("a.txt") }, ""},
		"all of it printed": {func(r *newsRig) {
			r.prints = now
			r.call(t.Context(), "bash", map[string]any{"command": "cat a.txt"})
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.save("a.txt", was)
			r.read("a.txt")
			r.save("a.txt", now)
			tc.look(r)
			r.expect("with the next message", "", tc.want)
			r.expect("told already", "", "")
		})
	}
	t.Run("a cell beside the one that kode changes", func(t *testing.T) {
		t.Parallel()
		r := newNewsRig(t, nil)
		r.save("lab.ipynb", book("a|x = 1|", "b|y = 2|", "c|z = 3|"))
		r.read("lab.ipynb")
		r.save("lab.ipynb", strings.ReplaceAll(book("a|x = 1|", "b|y = 2|", "c|z = 4|", "d|new|"), "},{", "},\n{"))
		r.call(t.Context(), "read_file", map[string]any{"path": "lab.ipynb", "start_line": 1, "end_line": 1})
		r.call(t.Context(), "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "insert", "cell": "a", "type": "code", "source": "of kode"})
		r.expect("with the next message", "", "lab.ipynb: changed cell 4 (id c); new cell 5 (id d)")
	})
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
	r.expect("back", "", "a.txt: there again, as it was")
}

// The model hears of a change each time that the content is another one than it was told of
// last, also when it is the same cell or line again.
func TestTheSamePlaceChangedAgainIsToldAgain(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("lab.ipynb", book("a|x|", "b|w = 1.0|", "c|z|"))
	r.read("lab.ipynb")
	r.save("a.txt", countedLines(1, 9))
	r.read("a.txt")
	for _, w := range []string{"2.0", "8.0"} {
		r.save("lab.ipynb", book("a|x|", "b|w = "+w+"|", "c|z|"))
		r.expect("w = "+w, "", "lab.ipynb: changed cell 2 (id b)")
		r.save("a.txt", strings.Replace(countedLines(1, 9), "line 5", w, 1))
		r.expect("line 5 is "+w, "", "a.txt: changed line 5")
		r.expect("nothing since", "", "")
	}
	r.save("lab.ipynb", book("a|x|", "b|w = 8.0|", "c|z = 1|"))
	r.expect("another cell", "", "lab.ipynb: changed cell 3 (id c)")
}

// A log is different at every look, and so is what a build writes. After ten times the model
// hears that it will not hear of it again until it looks.
func TestAFileThatChangesAllTheTimeGoesQuiet(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("out.log", countedLines(1, 10))
	for round := range 2 {
		r.read("out.log")
		var told []string
		for i := range 14 {
			r.save("out.log", countedLines(1, 11+20*round+i))
			if got := r.news("go on"); got != "" {
				told = append(told, got)
			}
		}
		if len(told) != 10 || strings.Contains(strings.Join(told[:len(told)-1], ""), "all the time") || !strings.Contains(told[len(told)-1], "it changes all the time") {
			t.Errorf("told %d times: %q", len(told), told)
		}
	}
}

// Whoever goes on with a conversation later hears which cell was changed in between, and of
// the next change as well.
func TestFileNewsGoOnAfterKodeWasLeft(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.reg.BeginTurn("01950000-0000-7000-8000-00000000000a", 1)
	r.save("lab.ipynb", book("a|x|", "b|w = 1.0|"))
	r.save("a.txt", "one\ntwo\n")
	r.read("lab.ipynb")
	r.read("a.txt")
	r.reg.EndTurn()
	r.save("a.txt", "one\nTWO\n")
	r.expect("before kode is left", "", "a.txt: changed line 2")

	r.start()
	r.reg.KnowFrom([]llm.Message{{Role: llm.RoleUser, Content: "see lab.ipynb and a.txt"}}, time.Now())
	r.save("lab.ipynb", book("a|x|", "b|w = 2.0|"))
	r.expect("with the first message", "", "lab.ipynb: changed cell 2 (id b)")
	r.save("lab.ipynb", book("a|x = 1|", "b|w = 2.0|"))
	r.expect("with the next one", "", "lab.ipynb: changed cell 1 (id a)")
	if r.env.tracker.Seen(r.path("lab.ipynb")) {
		t.Error("the file counts as read, so the agent could change it unseen")
	}
}

// What the user names lies where they have started kode, or else in the project.
func TestWhatTheUserNamesIsMeantFromWhereTheyAre(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, func(env *testSuiteEnv) { env.ws.CWD = filepath.Join(env.ws.WorktreeRoot, "hoc", "bai") })
	files := []string{"hoc/gd.ipynb", "hoc/bai/gd.ipynb", "hoc/bai/tuan1.ipynb", "gd.ipynb", "ghi-chu.md"}
	for _, name := range files {
		r.save(name, "one\n")
	}
	r.expect("when they are named", "nói về gd.ipynb, tuan1.ipynb và ghi-chu.md", "")
	for _, name := range files {
		r.save(name, "two\n")
	}
	r.expect("changed", "", "ghi-chu.md: changed line 1\nhoc/bai/tuan1.ipynb: changed line 1\nhoc/bai/gd.ipynb: changed line 1")
}

// An editor saves by itself while kode works. Only a command that names a file, or writes
// files without naming them, can have changed it.
func TestWhatTheUserSavesWhileACommandRunsIsTold(t *testing.T) {
	t.Parallel()
	for command, told := range map[string]bool{
		"ls": true, "pytest -q": true, "grep -i two .": true, "python run.py > /dev/null": true, "git log --format=%h": true, "cat b.txt": true, "git status": true,
		"sed -i s/two/2/ a.txt": false, "python fix.py A.txt": false, "gofmt -w .": false, "sed -i s/two/2/ *.txt": false, "git stash": false, "cd x && git checkout main": false,
		"npm run format": false, "npm run lint:fix": false, "prettier --write .": false, "cp -r new/ .": false, "go generate ./...": false, "rm -r *": false,
	} {
		for what, want := range map[string]string{"one\nkept\n": "a.txt: changed line 2", "": "a.txt: deleted"} {
			r := newNewsRig(t, nil)
			r.save("a.txt", "one\ntwo\n")
			r.read("a.txt")
			r.run = func(string) {
				if what == "" {
					_ = os.Remove(r.path("a.txt"))
					return
				}
				writeWorktreeFile(t, r.env.ws.WorktreeRoot, "a.txt", what)
			}
			r.call(t.Context(), "bash", map[string]any{"command": command})
			if !told {
				want = ""
			}
			r.expect(command, "", want)
		}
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

// A file that cannot be looked at for a moment is not one that is as it was.
func TestALookThatFailsSwallowsNoNews(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	here, away := r.path("sub"), filepath.Join(r.env.ws.HomeDir, "sub")
	failing := func(when string) {
		t.Helper()
		if err := errors.Join(os.Rename(here, away), os.Symlink(away, here)); err != nil {
			t.Fatal(err)
		}
		r.expect(when, "", "")
		if err := errors.Join(os.Remove(here), os.Rename(away, here)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(here, 0o700); err != nil {
		t.Fatal(err)
	}
	r.save("sub/a.txt", "one\n")
	r.read("sub/a.txt")
	r.save("sub/a.txt", "one\ntwo\n")
	failing("where the agent may not look")
	r.expect("where it may again", "", "sub/a.txt: new lines from line 2 on")
	r.save("sub/a.txt", "ONE\ntwo\n")
	failing("once more")
	r.expect("and again", "", "sub/a.txt: changed line 1")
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

// A file over the limit is never read, and so it is known by its size and time alone.
func TestFileNewsOfALargeFileThatTheUserOnceNamed(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("all.csv", "")
	for i, size := range []int64{11 << 20, 12 << 20} {
		if err := os.Truncate(r.path("all.csv"), size); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			r.reg.KnowFrom([]llm.Message{{Role: llm.RoleUser, Content: "see all.csv"}}, time.Now().Add(time.Minute))
			r.expect("as it was", "", "")
			continue
		}
		r.expect("changed", "", "all.csv: changed")
	}
}
