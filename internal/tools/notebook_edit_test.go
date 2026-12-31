package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// labNotebook is as Jupyter writes one, with what kode knows nothing about.
const labNotebook = `{
 "cells": [
  {
   "cell_type": "markdown",
   "id": "intro",
   "metadata": {"tags": ["giữ"], "zeta": 1.50, "alpha": 1e3},
   "source": [
    "# Hồi quy: $\\hat{y} = w x + b$\n",
    "Đọc trước <b>khi</b> chạy"
   ]
  },
  {
   "cell_type": "code",
   "execution_count": 7,
   "id": "3f2a-b_1",
   "metadata": {},
   "outputs": [
    {
     "name": "stdout",
     "output_type": "stream",
     "text": [
      "mất mát 0.5\n"
     ]
    }
   ],
   "source": [
    "w = 1\n",
    "print(w)"
   ]
  },
  {
   "source": "raw \u003ctext\u003e",
   "cell_type": "raw",
   "id": "last",
   "metadata": {}
  }
 ],
 "x_unknown": {"b": [1,2,  3], "a": null},
 "metadata": {
  "language_info": {"name": "python"}
 },
 "nbformat": 4,
 "nbformat_minor": 5
}
`

// notebookPieces are what the tests change in labNotebook.
const (
	labCode = `   "execution_count": 7,
   "id": "3f2a-b_1",
   "metadata": {},
   "outputs": [
    {
     "name": "stdout",
     "output_type": "stream",
     "text": [
      "mất mát 0.5\n"
     ]
    }
   ],
   "source": [
    "w = 1\n",
    "print(w)"
   ]
`
	labRaw = `,
  {
   "source": "raw \u003ctext\u003e",
   "cell_type": "raw",
   "id": "last",
   "metadata": {}
  }`
)

// withoutIDs is a notebook of the format before cells had ids.
func withoutIDs(notebook string) string {
	notebook = regexp.MustCompile(`(?m)^   "id": .*\n`).ReplaceAllString(notebook, "")
	return strings.Replace(notebook, `"nbformat_minor": 5`, `"nbformat_minor": 4`, 1)
}

// editNotebook writes content, reads it as an agent does and makes one call.
func editNotebook(t *testing.T, content string, call map[string]any) (tools.CallOutput, string) {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", content)
	readFile(t, reg, map[string]any{"path": "lab.ipynb"})
	call["path"] = "lab.ipynb"
	out, err := reg.Execute(context.Background(), "notebook_edit", mustJSON(t, call))
	if err != nil {
		t.Fatal(err)
	}
	now, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "lab.ipynb"))
	if err != nil {
		t.Fatal(err)
	}
	return out, string(now)
}

var freshID = regexp.MustCompile(`"id": ?"([a-z2-7]{8})"`)

// Every byte outside the cell stays: the test says what is replaced by what, and all
// else has to be as before.
func TestNotebookEditChangesNothingButTheCell(t *testing.T) {
	t.Parallel()
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	const compact = `{"cells":[{"cell_type":"code","source":["a"],"outputs":[],"execution_count":1},{"cell_type":"markdown","source":["b"],"metadata":{}}],"nbformat":4,"nbformat_minor":2}`
	for name, tc := range map[string]struct {
		content  string
		call     map[string]any
		old, new string
		said     string
	}{
		"a code cell loses what it printed": {
			labNotebook, map[string]any{"action": "replace", "cell": "3f2a-b_1", "source": "w = 2\n\nprint(\"đã & <xong>\\n\")\n"},
			labCode, `   "execution_count": null,
   "id": "3f2a-b_1",
   "metadata": {},
   "outputs": [],
   "source": [
    "w = 2\n",
    "\n",
    "print(\"đã & <xong>\\n\")\n"
   ]
`, "outputs of the cell came from its old source and are cleared",
		},
		"a markdown cell": {
			labNotebook, map[string]any{"action": "replace", "cell": "intro", "type": "markdown", "source": "$\\nabla L$ và 𝑤"},
			`    "# Hồi quy: $\\hat{y} = w x + b$\n",
    "Đọc trước <b>khi</b> chạy"
`, `    "$\\nabla L$ và 𝑤"
`, "updated lab.ipynb",
		},
		"a source that was one string becomes lines": {
			labNotebook, map[string]any{"action": "replace", "cell": "last", "source": "a\nb"},
			`"raw \u003ctext\u003e"`, "[\n    \"a\\n\",\n    \"b\"\n   ]", "updated lab.ipynb",
		},
		"an empty source": {
			labNotebook, map[string]any{"action": "replace", "cell": "last", "source": ""}, `"raw \u003ctext\u003e"`, `[]`, "updated lab.ipynb",
		},
		"by number where there are no ids": {
			withoutIDs(labNotebook), map[string]any{"action": "replace", "cell": 1, "source": "x"},
			`    "# Hồi quy: $\\hat{y} = w x + b$\n",
    "Đọc trước <b>khi</b> chạy"
`, `    "x"
`, "updated lab.ipynb",
		},
		"insert without ids": {
			withoutIDs(labNotebook), map[string]any{"action": "insert", "cell": "2", "type": "markdown", "source": "## Kết quả"},
			strings.Replace(labRaw, "   \"id\": \"last\",\n", "", 1), `,
  {
   "cell_type": "markdown",
   "metadata": {},
   "source": [
    "## Kết quả"
   ]
  }` + strings.Replace(labRaw, "   \"id\": \"last\",\n", "", 1), "the new cell is number 3; those behind it are now numbered from 4 on",
		},
		"delete the first": {
			compact, map[string]any{"action": "delete", "cell": "1", "source": ""},
			`{"cell_type":"code","source":["a"],"outputs":[],"execution_count":1},`, "", "the cells behind it are now numbered from 1 on",
		},
		"delete one in the middle": {
			labNotebook, map[string]any{"action": "delete", "cell": "3f2a-b_1"}, ",\n  {\n   \"cell_type\": \"code\",\n" + labCode + "  }", "", "updated lab.ipynb",
		},
		"delete the last": {labNotebook, map[string]any{"action": "delete", "cell": "last"}, labRaw, "", "updated lab.ipynb"},
		"delete the only one": {
			"{\"nbformat\": 4, \"cells\": [ {\"cell_type\": \"raw\", \"source\": \"\"} ]}", map[string]any{"action": "delete", "cell": "1"},
			`[ {"cell_type": "raw", "source": ""} ]`, `[]`, "updated lab.ipynb",
		},
		"in one line, as other programs write it": {
			compact, map[string]any{"action": "insert", "cell": "2", "type": "code", "source": "c\nd"},
			`}],`, `},{"cell_type":"code","execution_count":null,"metadata":{},"outputs":[],"source":["c\n","d"]}],`, "the new cell is number 3",
		},
		"in one line with spaces": {
			`{"cells": [], "nbformat": 4, "nbformat_minor": 4}`, map[string]any{"action": "insert", "type": "markdown", "source": "c\nd"},
			`[]`, `[{"cell_type": "markdown", "metadata": {}, "source": ["c\n", "d"]}]`, "the new cell is number 1",
		},
		"indented by tabs": {
			"{\n\t\"cells\": [],\n\t\"nbformat\": 3\n}", map[string]any{"action": "insert", "type": "markdown", "source": "c"},
			`[]`, "[\n\t\t{\n\t\t\t\"cell_type\": \"markdown\",\n\t\t\t\"metadata\": {},\n\t\t\t\"source\": [\n\t\t\t\t\"c\"\n\t\t\t]\n\t\t}\n\t]", "the new cell is number 1",
		},
		"Windows line ends": {
			crlf(labNotebook), map[string]any{"action": "replace", "cell": "intro", "source": "a\nb"},
			crlf(`    "# Hồi quy: $\\hat{y} = w x + b$\n",
    "Đọc trước <b>khi</b> chạy"
`), crlf(`    "a\n",
    "b"
`), "updated lab.ipynb",
		},
		"written with ensure_ascii": {
			"{\n  \"cells\": [\n    {\n      \"source\": [\n        \"gi\\u1eef\"\n      ],\n      \"cell_type\": \"markdown\"\n    }\n  ],\n  \"nbformat\": 4\n}",
			map[string]any{"action": "replace", "cell": "1", "source": "é\n𝑤"},
			`"gi\u1eef"`, `"\u00e9\n",` + "\n        " + `"\ud835\udc64"`, "updated lab.ipynb",
		},
		"an escape in the code of a cell is none of the file": {
			`{"cells": [{"cell_type": "code", "source": ["'\\u1eef'"]}]}`, map[string]any{"action": "replace", "cell": "1", "source": "'ữ'"},
			`'\\u1eef'`, `'ữ'`, "updated lab.ipynb",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if strings.Count(tc.content, tc.old) != 1 {
				t.Fatalf("the notebook holds %q %d times", tc.old, strings.Count(tc.content, tc.old))
			}
			out, now := editNotebook(t, tc.content, tc.call)
			if out.IsError || !strings.Contains(out.Content, tc.said) {
				t.Errorf("the answer is %+v, want %q", out, tc.said)
			}
			if want := strings.Replace(tc.content, tc.old, tc.new, 1); now != want {
				t.Errorf("the file is now\n%s\nwant\n%s", now, want)
			}
			if !json.Valid([]byte(now)) {
				t.Errorf("no valid JSON: %s", now)
			}
		})
	}
}

// A new cell gets an id of its own where the format has them, and the answer names it.
func TestNotebookEditGivesANewCellAnID(t *testing.T) {
	t.Parallel()
	out, now := editNotebook(t, labNotebook, map[string]any{"action": "insert", "type": "code", "source": "import torch"})
	id := freshID.FindStringSubmatch(now)
	if out.IsError || id == nil || !strings.Contains(out.Content, "the new cell is number 1 and has the id "+id[1]) || strings.Contains(out.Content, "numbered from") {
		t.Fatalf("the answer is %+v, the file\n%s", out, now)
	}
	want := strings.Replace(labNotebook, "  {\n", `  {
   "cell_type": "code",
   "execution_count": null,
   "id": "`+id[1]+`",
   "metadata": {},
   "outputs": [],
   "source": [
    "import torch"
   ]
  },
  {
`, 1)
	if now != want {
		t.Errorf("the file is now\n%s\nwant\n%s", now, want)
	}
}

func TestNotebookEditSaysWhatToDoInstead(t *testing.T) {
	t.Parallel()
	const mixed = `{"cells": [{"cell_type": "raw", "source": "a"}, {"cell_type": "raw", "source": "b", "id": "1"}, {"cell_type": "raw", "id": "no source"}]}`
	replace := func(cell string) map[string]any {
		return map[string]any{"action": "replace", "cell": cell, "source": "x"}
	}
	for name, tc := range map[string]struct {
		content string
		call    map[string]any
		want    string
	}{
		"no action":                      {labNotebook, map[string]any{"cell": "intro"}, `action is ""; it has to be replace, insert or delete`},
		"no cell":                        {labNotebook, map[string]any{"action": "delete"}, "delete needs cell"},
		"no source":                      {labNotebook, map[string]any{"action": "replace", "cell": "intro"}, "replace needs source"},
		"no type":                        {labNotebook, map[string]any{"action": "insert", "source": "x"}, `the type of the new cell is ""; it has to be code or markdown`},
		"a source to delete":             {labNotebook, map[string]any{"action": "delete", "cell": "intro", "source": "x"}, "delete takes no source"},
		"an argument of another tool":    {labNotebook, map[string]any{"action": "insert", "cell_id": "last", "type": "code", "source": "x"}, `unknown field "cell_id"`},
		"a number where there are ids":   {labNotebook, replace("2"), "cell 2 goes by its id, which is 3f2a-b_1"},
		"an unknown cell":                {labNotebook, replace("gone"), `it has no cell "gone"; read_file shows what each cell is called`},
		"a number behind the last":       {withoutIDs(labNotebook), replace("4"), `it has no cell "4"`},
		"another type":                   {labNotebook, map[string]any{"action": "replace", "cell": "intro", "type": "code", "source": "x"}, "cell intro is a markdown cell; to have a code cell there, insert one behind it"},
		"the same source":                {labNotebook, map[string]any{"action": "replace", "cell": "3f2a-b_1", "source": "w = 1\nprint(w)"}, "has this source already; nothing was changed"},
		"an id that is a number, too":    {mixed, replace("1"), "two cells are called 1"},
		"a cell without source":          {mixed, replace("3"), "cell 3 has no source"},
		"no valid JSON":                  {`{"cells": [`, replace("1"), "it is no valid notebook (unexpected end of JSON input); read_file with start_line shows its text, and edit_file repairs it"},
		"a list":                         {`[1]`, replace("1"), "it is no valid notebook"},
		"an old format without the list": {`{"worksheets": [], "nbformat": 3}`, replace("1"), `it has no list of "cells"`},
		"the list under another name":    {`{"Cells": [], "nbformat": 4}`, map[string]any{"action": "insert", "type": "code", "source": "x"}, `it has no list of "cells"`},
		"a file over the limit":          {`{"cells": []}`, map[string]any{"action": "insert", "type": "code", "source": strings.Repeat("x", 10<<20)}, "grow over the 10 MiB"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, now := editNotebook(t, tc.content, tc.call)
			if !out.IsError || !strings.Contains(out.Content, tc.want) || !strings.HasPrefix(out.Content, "notebook_edit") && !strings.HasPrefix(out.Content, "invalid notebook_edit") {
				t.Errorf("the answer is %.400q, want %q", out.Content, tc.want)
			}
			if now != tc.content {
				t.Errorf("the file is now %q", now)
			}
		})
	}
}

// What read_file shows is what notebook_edit takes, an id only when it names one cell.
func TestReadFileShowsWhatNamesACell(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	head := func(content string) string {
		writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", content)
		return readFile(t, reg, map[string]any{"path": "lab.ipynb"}).Content
	}
	const pointer = "change a cell with notebook_edit, which tool_search finds when it is not among your tools; start_line shows the JSON)\n"
	if got := head(labNotebook); !strings.HasPrefix(got, "file: lab.ipynb (notebook, 3 cells; "+pointer+"[cell 1, markdown, id intro]\n# Hồi quy") || !strings.Contains(got, "\n[cell 2, code, id 3f2a-b_1]\n") {
		t.Errorf("with ids: %s", got)
	}
	odd := `{"cells": [{"cell_type": "raw", "id": "a"}, {"cell_type": "raw", "id": "a"}, {"cell_type": "raw", "id": "b\u001b[2J"}, {"cell_type": "raw", "id": 5}, {"cell_type": "raw", "id": "c"}]}`
	if got := head(odd); !strings.HasSuffix(got, "[cell 1, raw]\n\n[cell 2, raw]\n\n[cell 3, raw]\n\n[cell 4, raw]\n\n[cell 5, raw, id c]") {
		t.Errorf("with ids that name no cell: %q", got)
	}
	if got := head(`{"cells": [], "nbformat": 4}`); got != "file: lab.ipynb (notebook, 0 cells; "+pointer+`{"cells": [], "nbformat": 4}` {
		t.Errorf("without cells: %q", got)
	}
}

// notebook_edit keeps the rules of edit_file: the file was read as it is, the mode and
// the bounds allow it, and a hook that guards edit_file guards it as well.
func TestNotebookEditKeepsTheRulesOfAnEdit(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "guard", Matcher: "^(edit_file|write_file)$", Command: []string{"guard"}}}
	guarded := 0
	blocks := false
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if guarded++; blocks {
				return procgroup.Result{ExitCode: 2, Stderr: []byte("not this one")}, nil
			}
			return procgroup.Result{}, nil
		}
	})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "lab.ipynb", labNotebook)
	call := func(ctx context.Context, path string) tools.CallOutput {
		t.Helper()
		out, err := reg.Execute(ctx, "notebook_edit", mustJSON(t, map[string]any{"path": path, "action": "replace", "cell": "intro", "source": "x"}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	refused := func(out tools.CallOutput, want string) {
		t.Helper()
		if now, err := os.ReadFile(filepath.Join(root, "lab.ipynb")); err != nil || !out.IsError || !strings.Contains(out.Content, want) || !strings.Contains(string(now), "Hồi quy") {
			t.Errorf("got %+v (%v), want a refusal with %q", out, err, want)
		}
	}
	ctx := context.Background()

	refused(call(ctx, "lab.ipynb"), "notebook_edit lab.ipynb: not done, as the file has to be read first")
	readFile(t, reg, map[string]any{"path": "lab.ipynb"})
	refused(call(tools.WithAgentContext(ctx, tools.AgentContext{Name: "task", IsSubagent: true, ReadTracker: tools.NewReadTracker()}), "lab.ipynb"), "has to be read first")
	refused(call(tools.WithAgentContext(ctx, tools.AgentContext{Name: "explore", IsSubagent: true, Authorizer: env.authorizer.NarrowChild(true, nil), ReadTracker: env.tracker}), "lab.ipynb"), "blocked in plan/read-only mode")
	writeWorktreeFile(t, root, "lab.ipynb", labNotebook+"\n")
	refused(call(ctx, "lab.ipynb"), "the file has changed since it was read")
	readFile(t, reg, map[string]any{"path": "lab.ipynb"})
	before := guarded
	refused(call(ctx, "../lab.ipynb"), "outside")
	refused(call(ctx, "lab.json"), "lab.json is no notebook (.ipynb); change it with edit_file")
	if guarded != before {
		t.Error("the hook was asked about a call that is refused anyway")
	}
	blocks = true
	refused(call(ctx, "lab.ipynb"), "not this one")
	blocks = false
	if out := call(ctx, "gone.ipynb"); !out.IsError || !strings.Contains(out.Content, "file does not exist") {
		t.Errorf("a file that is not there: %+v", out)
	}
	if out := call(ctx, "lab.ipynb"); out.IsError {
		t.Errorf("a permitted call: %+v", out)
	}
	// What the agent has written it knows.
	execToolOK(t, reg, "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "delete", "cell": "intro"})
}

// The person who approves and the conversation see the code of the cell, not its JSON.
func TestNotebookEditIsShownAsCode(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "fmt", Glob: "*.ipynb", Command: []string{"fmt", "{file}"}}}
	var asked ui.EditPrompt
	approves := true
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
			asked = req
			return ui.ApprovalResult{Approved: approves, Choice: ui.ChoiceYes}, nil
		}}
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			path := filepath.Join(env.ws.WorktreeRoot, "lab.ipynb")
			raw, err := os.ReadFile(path)
			if err != nil {
				return procgroup.Result{}, err
			}
			return procgroup.Result{}, os.WriteFile(path, []byte(strings.ReplaceAll(string(raw), "w=2", "w = 2")), 0o600)
		}
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", labNotebook)
	readFile(t, reg, map[string]any{"path": "lab.ipynb"})
	for _, tc := range []struct {
		call         map[string]any
		does         string
		was, is, now string
		summary      string
	}{
		{map[string]any{"action": "replace", "cell": "3f2a-b_1", "source": "w=2\nprint(w)"}, "replace cell 2 (id 3f2a-b_1) and clear its outputs", "w = 1\nprint(w)", "w=2\nprint(w)", "w = 2\nprint(w)", "+1 -1; reformatted by fmt"},
		{map[string]any{"action": "insert", "cell": "last", "type": "markdown", "source": "a\nb"}, "insert a markdown cell behind cell 3 (id last)", "", "a\nb", "a\nb", "+2"},
		{map[string]any{"action": "insert", "type": "code", "source": "c"}, "insert a code cell as the first one", "", "c", "c", "+1"},
		{map[string]any{"action": "delete", "cell": "intro"}, "delete cell 2 (id intro)", "# Hồi quy: $\\hat{y} = w x + b$\nĐọc trước <b>khi</b> chạy", "", "", "-2"},
	} {
		tc.call["path"] = "lab.ipynb"
		out := execToolOK(t, reg, "notebook_edit", tc.call)
		if asked.Operation != "notebook_edit" || asked.Path != "lab.ipynb" || asked.Does != tc.does || asked.OldContent != tc.was || asked.NewContent != tc.is {
			t.Errorf("asked %+v, want %+v", asked, tc)
		}
		if want := (ui.FileDiff{Path: "lab.ipynb", OldContent: tc.was, NewContent: tc.now}); len(out.Changes) != 1 || out.Changes[0] != want || out.Summary != tc.summary {
			t.Errorf("shown %+v with %q, want %+v with %q", out.Changes, out.Summary, want, tc.summary)
		}
	}
	approves = false
	if out, err := reg.Execute(context.Background(), "notebook_edit", mustJSON(t, map[string]any{"path": "lab.ipynb", "action": "delete", "cell": "last"})); err != nil || !out.UserRejected {
		t.Errorf("a no gives %+v, %v", out, err)
	}
	if _, label := reg.Risk("notebook_edit", json.RawMessage(`{"path":"lab.ipynb","action":"delete","cell":2}`)); label != "notebook_edit lab.ipynb: delete cell 2" {
		t.Errorf("the call is called %q", label)
	}
}

func TestNotebookEditIsRewound(t *testing.T) {
	t.Parallel()
	const sessID = "01950000-0000-7000-8000-0000000000b1"
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", labNotebook)
	reg.BeginTurn(sessID, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "lab.ipynb"})
	execToolOK(t, reg, "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "delete", "cell": "intro"})
	reg.EndTurn()
	plan, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := reg.ExecuteRestore(context.Background(), plan, false); err != nil || len(out.Restored) != 1 {
		t.Fatalf("restored %+v, %v", out, err)
	}
	if now, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "lab.ipynb")); err != nil || string(now) != labNotebook {
		t.Errorf("after the rewind (%v):\n%s", err, now)
	}
}

// A PostToolUse hook that formats the notebook leaves it known to the agent.
func TestNotebookStaysReadAfterAHookOfEditFile(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "fmt", Matcher: "edit_file", Command: []string{"fmt"}}}
	path := filepath.Join(env.ws.WorktreeRoot, "lab.ipynb")
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			raw, err := os.ReadFile(path)
			if err != nil {
				return procgroup.Result{}, err
			}
			return procgroup.Result{}, os.WriteFile(path, append(raw, '\n'), 0o600)
		}
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", labNotebook)
	execToolOK(t, reg, "read_file", map[string]any{"path": "lab.ipynb"})
	for _, cell := range []string{"intro", "last"} {
		execToolOK(t, reg, "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "delete", "cell": cell})
	}
	if now, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(now), "}\n\n\n") {
		t.Errorf("the hook did not run (%v):\n%s", err, now)
	}
}

// A hook that asks is answered in the dialog that shows the cell, also in a mode that asks
// for no edit.
func TestAHookThatAsksShowsTheCell(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "asker", Matcher: "edit_file", Command: []string{"ask"}}}
	var asked []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
			asked = append(asked, req.Does)
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte(`{"decision":"ask","reason":"look first"}`)}, nil
		}
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "lab.ipynb", withoutIDs(labNotebook))
	execToolOK(t, reg, "read_file", map[string]any{"path": "lab.ipynb"})
	execToolOK(t, reg, "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "delete", "cell": "3"})
	if len(asked) != 1 || asked[0] != "delete cell 3" {
		t.Errorf("asked %q", asked)
	}
}
