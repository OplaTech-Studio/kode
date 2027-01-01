package tools_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// labOf is a notebook with code cells as "count|source|output", where an output that begins
// with ! is an error and a source that begins with # a text cell. more stands in the
// metadata of every cell.
func labOf(more string, cells ...string) string {
	var out []string
	for i, c := range cells {
		part := strings.SplitN(c, "|", 3)
		if text, ok := strings.CutPrefix(part[1], "#"); ok {
			out = append(out, fmt.Sprintf(`{"cell_type":"markdown","id":"c%d","metadata":{},"source":[%q]}`, i+1, text))
			continue
		}
		outputs := ""
		if name, failed := strings.CutPrefix(part[2], "!"); failed {
			outputs = fmt.Sprintf(`{"output_type":"error","ename":%q,"evalue":"x","traceback":[]}`, name)
		} else if part[2] != "" {
			outputs = fmt.Sprintf(`{"output_type":"stream","name":"stdout","text":[%q]}`, part[2])
		}
		out = append(out, fmt.Sprintf(`{"cell_type":"code","id":"c%d","execution_count":%s,"metadata":{%s},"source":[%q],"outputs":[%s]}`, i+1, part[0], more, part[1], outputs))
	}
	return `{"cells":[` + strings.Join(out, ",") + `],"metadata":{"kernelspec":{"name":"python3","display_name":"Python 3"}},"nbformat":4,"nbformat_minor":5}`
}

const shown = "lab.ipynb shows no run of its code cells, as they are now, from the first to the last in a new kernel. "

// missing is what an answer is held back for.
func (r *newsRig) missing(answer string) string {
	r.t.Helper()
	notebook, missing := r.reg.UnrunNotebook(r.t.Context(), answer)
	if notebook == "" && missing != "" {
		r.t.Errorf("of no notebook the model hears %q", missing)
	}
	return missing
}

func (r *newsRig) bash(command string) string {
	r.t.Helper()
	return r.call(r.t.Context(), "bash", map[string]any{"command": command})
}

func (r *newsRig) writeLab(cells ...string) string {
	r.t.Helper()
	return r.call(r.t.Context(), "write_file", map[string]any{"path": "lab.ipynb", "content": labOf("", cells...)})
}

// A model that writes a lab in ten calls hears once that nobody has run it, and again when
// it changes one that ran.
func TestTheModelHearsOnceThatALabHasNotRun(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.onPath = []string{"jupyter", "jupyter-nbconvert"}
	edit := func(cell, source string) string {
		t.Helper()
		return r.call(t.Context(), "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "replace", "cell": cell, "source": source})
	}
	expect := func(when, got string, told bool) {
		t.Helper()
		if strings.Contains(got, "[kode: "+shown) != told {
			t.Errorf("%s: %q, want it told: %v", when, got, told)
		}
	}
	first := r.writeLab("null|#intro|", "null|x = 1|", "null|print(x)|")
	expect("written", first, true)
	if want := "`jupyter nbconvert --to notebook --execute --inplace lab.ipynb` runs them and keeps what they print; one that trains or downloads for long does it then, too.]"; !strings.HasSuffix(first, want) {
		t.Errorf("the way to run it is not in %q", first)
	}
	expect("another cell", edit("c2", "x = 2"), false)
	expect("and another", edit("c3", "print(x + 1)"), false)

	r.run = func(string) {
		writeWorktreeFile(t, r.env.ws.WorktreeRoot, "lab.ipynb", labOf(`"execution":{"iopub.execute_input":"2027"}`, "null|#intro|", "1|x = 2|", "2|print(x + 1)|3"))
	}
	expect("run", r.bash("jupyter nbconvert --execute --inplace lab.ipynb"), false)
	if got := r.missing("see lab.ipynb"); got != "" {
		t.Errorf("handed over after its run: %q", got)
	}
	r.run = nil
	r.read("lab.ipynb")
	expect("only a text changed", edit("c1", "Intro"), false)
	expect("a cell changed after the run", edit("c2", "x = 3"), true)
	expect("and another one", edit("c3", "print(x)"), false)

	const answer = "The lab is ready: [lab.ipynb](lab.ipynb). Run it from top to bottom."
	if got := r.missing(answer); !strings.HasPrefix(got, shown) {
		t.Errorf("handed over without a run: %q", got)
	}
	if got := r.missing(answer); got != "" {
		t.Errorf("handed over again as it was: %q", got)
	}
}

// What the programs leave in the file, after kode has written it, is all that counts.
func TestARunIsReadFromTheFile(t *testing.T) {
	t.Parallel()
	const failed = "lab.ipynb: cell 2 (id c2) ended with NameError in its last run."
	lab := []string{"null|x = 1|", "null|print(x)|"}
	for name, tc := range map[string]struct {
		lab       []string // as kode writes it
		file, now string   // what a command leaves, and where
		told      string   // behind the command
		handed    string   // with the last answer
	}{
		"run from the first to the last":     {lab, "lab.ipynb", labOf("", "1|x = 1|", "2|print(x)|1"), "", ""},
		"into another file":                  {lab, "out.ipynb", labOf("", "1|x = 1|", "2|print(x)|1"), "", ""},
		"into the temporary directory":       {lab, "$TMPDIR/out.ipynb", labOf("", "1|x = 1|", "2|print(x)|1"), "", ""},
		"with parameters put in":             {lab, "out.ipynb", strings.Replace(labOf("", "1|x = 9|", "2|x = 1|", "3|print(x)|1"), `"metadata":{}`, `"metadata":{"tags":["injected-parameters"]}`, 1), "", ""},
		"an empty cell is never run":         {append([]string{"null|  |"}, lab...), "lab.ipynb", labOf("", "null|  |", "1|x = 1|", "2|print(x)|1"), "", ""},
		"cells that a run leaves out":        {[]string{"null|train()|"}, "lab.ipynb", labOf(`"tags":["skip-execution"]`, "null|train()|"), "", ""},
		"an error":                           {lab, "lab.ipynb", labOf("", "1|x = 1|", "2|print(x)|!NameError"), "[kode: " + failed + "]", failed},
		"an error that is meant":             {lab, "lab.ipynb", labOf(`"tags":["raises-exception"]`, "1|x = 1|", "2|print(x)|!NameError"), "", ""},
		"only the first ones":                {lab, "lab.ipynb", labOf("", "1|x = 1|", "null|print(x)|"), "", shown},
		"in a kernel that had run others":    {lab, "lab.ipynb", labOf("", "4|x = 1|", "5|print(x)|1"), "", shown},
		"in another order":                   {lab, "lab.ipynb", labOf("", "2|x = 1|", "1|print(x)|1"), "", shown},
		"another code than the one that ran": {lab, "out.ipynb", labOf("", "1|x = 1|", "2|print(2)|2"), "", shown},
		"numbers that no run has made":       {[]string{"1|x = 1|", "2|print(x)|1"}, "lab.ipynb", strings.ReplaceAll(labOf("", "1|x = 1|", "2|print(x)|1"), "},", "},\n "), "", shown},
		"nothing but text":                   {[]string{"null|#a|"}, "lab.ipynb", labOf("", "null|#b|"), "", ""},
		"no notebook any more":               {lab, "lab.ipynb", "{", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.writeLab(tc.lab...)
			r.run = func(string) {
				path := r.path(tc.file)
				if name, ok := strings.CutPrefix(tc.file, "$TMPDIR/"); ok {
					path = filepath.Join(r.env.ws.SandboxTmpDir, name)
				}
				if err := os.WriteFile(path, []byte(tc.now), 0o600); err != nil {
					t.Error(err)
				}
			}
			r.prints = "[NbConvertApp] Writing 812 bytes to " + tc.file + "\n"
			out := r.bash("./run.sh")
			if _, told, _ := strings.Cut(out, "[kode: "); told != strings.TrimPrefix(tc.told, "[kode: ") {
				t.Errorf("behind the command: %q, want %q", out, tc.told)
			}
			if got := r.missing("Open `lab.ipynb` now."); (got == "") != (tc.handed == "") || !strings.HasPrefix(got, tc.handed) {
				t.Errorf("with the last answer: %q, want %q", got, tc.handed)
			}
		})
	}
}

// A run ends long after its command began, and the user may save another file meanwhile.
func TestALongRunIsNoNewsOfSomebodyElse(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.writeLab("null|x = 1|")
	r.save("notes.txt", "one\n")
	r.read("notes.txt")
	r.run = func(string) {
		for name, now := range map[string]string{"lab.ipynb": labOf("", "1|x = 1|1"), "notes.txt": "two\n"} {
			writeWorktreeFile(t, r.env.ws.WorktreeRoot, name, now)
			if later := time.Now().Add(time.Minute); os.Chtimes(r.path(name), later, later) != nil {
				t.Error("no time set")
			}
		}
	}
	r.bash("jupyter nbconvert --to notebook --execute --inplace lab.ipynb")
	r.expect("after the run", "", "notes.txt: changed line 1")
}

// The user works in a notebook with a red cell while kode runs it. A run changes no cell.
func TestACellChangedDuringARunIsTold(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("lab.ipynb", labOf("", "1|x = 1|", "2|y|!NameError"))
	r.read("lab.ipynb")
	r.run = func(string) {
		writeWorktreeFile(t, r.env.ws.WorktreeRoot, "lab.ipynb", labOf("", "1|x = 2|", "2|y|!NameError"))
	}
	r.bash("jupyter nbconvert --execute --stdout --to notebook lab.ipynb")
	r.expect("afterwards", "", "lab.ipynb: changed cell 1 (id c1)")
}

// In a notebook that the user has open the cells have run in the order in which they were
// needed. A reminder after each edit would only be in the way, and to run it in place would
// write over what they have open.
func TestTheNotebookOfTheUserIsNoLab(t *testing.T) {
	t.Parallel()
	edit := func(r *newsRig, source string) string {
		return r.call(t.Context(), "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "replace", "cell": "c1", "source": source})
	}
	for name, begin := range map[string]func(r *newsRig){
		"one that they made": func(r *newsRig) { r.save("lab.ipynb", labOf("", "7|x = 1|", "3|y = 2|")) },
		"one that kode made and they have run": func(r *newsRig) {
			r.writeLab("null|x = 1|", "null|y = 2|")
			r.save("lab.ipynb", labOf("", "7|x = 1|", "3|y = 2|"))
		},
		"one that kode made, run from the first to the last": func(r *newsRig) {
			r.writeLab("null|x = 1|", "null|y = 2|")
			r.save("lab.ipynb", labOf("", "1|x = 1|", "2|y = 2|"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			begin(r)
			r.read("lab.ipynb")
			for _, source := range []string{"x = 2", "x = 3"} {
				if out := edit(r, source); strings.Contains(out, "run") {
					t.Errorf("an edit answers %q", out)
				}
				if notebook, got := r.reg.UnrunNotebook(t.Context(), "I changed lab.ipynb"); notebook+got != "" {
					t.Errorf("before the answer: %q of %q", got, notebook)
				}
			}
			r.run = func(string) {
				writeWorktreeFile(t, r.env.ws.WorktreeRoot, "lab.ipynb", labOf("", "1|x = 3|!NameError", "2|y = 2|"))
			}
			if out := r.bash("jupyter nbconvert --allow-errors --execute --inplace lab.ipynb"); strings.Contains(out, "last run") {
				t.Errorf("a run answers %q", out)
			}
		})
	}
	r := newNewsRig(t, nil)
	r.writeLab("null|x = 1|", "null|y = 2|")
	r.save("lab.ipynb", labOf("", "5|x = 1|", "null|y = 2|"))
	if got := r.missing("see lab.ipynb"); got != "" {
		t.Errorf("one that they are running: %q", got)
	}
}

// An editor does not see that kode has changed the notebook that it shows. What the user is
// not told of is lost with their next save.
func TestTheUserHasToLoadTheirNotebookAgain(t *testing.T) {
	t.Parallel()
	const again = "load it again"
	r := newNewsRig(t, nil)
	r.save("gd.ipynb", labOf("", "7|x = 1|", "3|y = 2|"))
	r.read("gd.ipynb")
	edit := func(name, source string) string {
		return r.call(t.Context(), "notebook_edit", map[string]any{"path": name, "action": "replace", "cell": "c1", "source": source})
	}
	if out := edit("gd.ipynb", "x = 2"); strings.Count(out, again) != 1 || !strings.Contains(out, "gd.ipynb") {
		t.Errorf("the first change answers %q", out)
	}
	if out := edit("gd.ipynb", "x = 3"); strings.Contains(out, again) {
		t.Errorf("the second one of the same turn answers %q", out)
	}
	r.news("thanks")
	if out := edit("gd.ipynb", "x = 4"); !strings.Contains(out, again) {
		t.Errorf("one after the next message answers %q", out)
	}
	r.news("run it")
	r.run = func(string) {
		writeWorktreeFile(t, r.env.ws.WorktreeRoot, "gd.ipynb", labOf("", "1|x = 4|", "2|y = 2|"))
	}
	if out := r.bash("jupyter nbconvert --execute --inplace gd.ipynb"); !strings.Contains(out, again) {
		t.Errorf("a run in place answers %q", out)
	}
	r.run = nil
	if out := r.writeLab("null|x = 1|"); strings.Contains(out, again) {
		t.Errorf("a notebook that kode has just made answers %q", out)
	}
	if out := edit("lab.ipynb", "x = 2"); strings.Contains(out, again) {
		t.Errorf("and a change of it %q", out)
	}
}

// A person reads the cells of a notebook that is to be written, and not its JSON.
func TestTheQuestionOfANewNotebookShowsItsCells(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	if err := r.env.authorizer.SetMode("default"); err != nil {
		t.Fatal(err)
	}
	question := func(cells ...string) (was, is string) {
		t.Helper()
		before := len(r.asked)
		r.writeLab(cells...)
		if len(r.asked) != before+1 {
			t.Fatalf("%d questions, want one", len(r.asked)-before)
		}
		return r.asked[before].OldContent, r.asked[before].NewContent
	}
	const first = "[cell 1, markdown]\nintro\n\n[cell 2, code]\nx = 1\n"
	if was, is := question("null|#intro|", "null|x = 1|"); was != "" || is != first {
		t.Errorf("a new one is shown as %q in place of %q", is, was)
	}
	if was, is := question("null|#intro|", "null|x = 2|"); was != first || is != strings.Replace(first, "x = 1", "x = 2", 1) {
		t.Errorf("a changed one is shown as %q in place of %q", is, was)
	}
	// What the cells do not show is shown as it stands in the file.
	if was, is := question("null|#intro|", "1|x = 2|"); !strings.Contains(was, `"execution_count":null`) || !strings.Contains(is, `"execution_count":1`) {
		t.Errorf("another number of a run is shown as %q in place of %q", is, was)
	}
	if _, is := question("null|#intro|", "1|x = 3|<script>"); !strings.Contains(is, "[output of cell 2]\n<script>\n") {
		t.Errorf("an output is shown as %q", is)
	}
	before := len(r.asked)
	if out := r.writeLab("null|#intro|", "1|x = 3|<script>"); len(r.asked) != before || !strings.Contains(out, "as it was") {
		t.Errorf("%d questions for a write that changes nothing, which answers %q", len(r.asked)-before, out)
	}
}

// What euporie and nbconvert leave is read, changed and judged like any other.
func TestALabSavedByEuporie(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.writeLab("null|x = 1|")
	ran := strings.NewReplacer(`"execution_count": null`, `"execution_count": 1`, `"metadata": {"jupyter"`, `"metadata": {"execution": {"iopub.status.idle": "2027-01-01T15:42:14Z"}, "jupyter"`).Replace(euporieLab)
	r.run = func(string) { writeWorktreeFile(t, r.env.ws.WorktreeRoot, "lab.ipynb", ran) }
	r.bash("jupyter nbconvert --to notebook --execute --inplace lab.ipynb")
	if got := r.missing("see lab.ipynb"); got != "" {
		t.Errorf("after a run from the first to the last: %q", got)
	}
	if out := r.call(t.Context(), "read_file", map[string]any{"path": "lab.ipynb"}); !strings.Contains(out, "[cell 2, code, id b2]\nw = 4.0 # moi\neta = 0.1") {
		t.Errorf("read_file shows %q", out)
	}
	r.call(t.Context(), "notebook_edit", map[string]any{"path": "lab.ipynb", "action": "replace", "cell": "b2", "source": "w = 5.0"})
	now, err := os.ReadFile(r.path("lab.ipynb"))
	if err != nil || !strings.Contains(string(now), `"source": ["w = 5.0"]`) && !strings.Contains(string(now), `"w = 5.0"`) || !strings.Contains(string(now), `"source_hidden": false`) {
		t.Errorf("notebook_edit makes of it %s (%v)", now, err)
	}
}

func TestOnlyALabOfKodeIsSpokenOf(t *testing.T) {
	t.Parallel()
	r := newNewsRig(t, nil)
	r.save("lab.ipynb", labOf("", "3|x = 1|", "null|y|"))
	r.read("lab.ipynb")
	if out, got := r.bash("grep x lab.ipynb"), r.missing("lab.ipynb is yours"); strings.Contains(out, "[kode:") || got != "" {
		t.Errorf("of a notebook of the user the model hears %q and %q", out, got)
	}
	r.run = func(string) {
		writeWorktreeFile(t, r.env.ws.WorktreeRoot, "labs/Bài 1.ipynb", labOf("", "null|x = 1|"))
	}
	r.prints = "wrote labs/Bài 1.ipynb\n"
	if out := r.bash("python make_lab.py"); !strings.Contains(out, "[kode: labs/Bài 1.ipynb shows no run") {
		t.Errorf("of one that a script has made: %q", out)
	}
}

// A kernel listens somewhere. Where no command may do that without the network, the way to run
// a lab says so, and not where kode has no sandbox around its commands.
func TestTheWayToRunALabWhereNoPortCanBeOpened(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]bool{"acceptEdits": true, "bypassPermissions": false} {
		r := newNewsRig(t, nil)
		r.onPath, r.closed = []string{"jupyter", "jupyter-nbconvert"}, true
		r.start()
		if err := r.env.authorizer.SetMode(agent.Mode(mode)); err != nil {
			t.Fatal(err)
		}
		if out := r.writeLab("null|x = 1|"); strings.Contains(out, `"network": true`) != want || !strings.Contains(out, "nbconvert") {
			t.Errorf("in mode %s: %q", mode, out)
		}
	}
}

// Only a command that can work here is named, or what is missing for one.
func TestTheWayToRunALab(t *testing.T) {
	t.Parallel()
	all := []string{"jupyter", "jupyter-nbconvert"}
	const keeps = " and keeps what they print; one that trains or downloads for long does it then, too."
	for name, tc := range map[string]struct {
		path   string
		files  []string
		onPath []string
		kernel string
		want   string
	}{
		"in the environment of the project": {"lab.ipynb", []string{".venv/pyvenv.cfg", ".venv/bin/jupyter", ".venv/bin/jupyter-nbconvert"}, all, "python3", "`.venv/bin/jupyter nbconvert --to notebook --execute --inplace lab.ipynb` runs them" + keeps},
		"in the one beside the lab":         {"ml/a b/lab.ipynb", []string{".venv/pyvenv.cfg", "ml/venv/pyvenv.cfg", "ml/venv/bin/jupyter", "ml/venv/bin/jupyter-nbconvert"}, nil, "python3", "`ml/venv/bin/jupyter nbconvert --to notebook --execute --inplace 'ml/a b/lab.ipynb'` runs them" + keeps},
		"installed elsewhere":               {"lab.ipynb", []string{".venv/pyvenv.cfg"}, all, "python3", "`jupyter nbconvert --to notebook --execute --inplace lab.ipynb` runs them" + keeps + " It is the jupyter on the PATH, which may take another Python: .venv has no nbconvert."},
		"another language":                  {"lab.ipynb", []string{".venv/pyvenv.cfg"}, all, "ir", "`jupyter nbconvert --to notebook --execute --inplace lab.ipynb` runs them" + keeps},
		"no environment":                    {"lab.ipynb", nil, all, "", "`jupyter nbconvert --to notebook --execute --inplace lab.ipynb` runs them" + keeps},
		"jupyter that cannot run it":        {"lab.ipynb", []string{".venv/pyvenv.cfg", ".venv/bin/jupyter"}, []string{"jupyter"}, "python3", "There is no jupyter nbconvert that could run them, neither in .venv nor on the PATH."},
		"nothing":                           {"lab.ipynb", nil, nil, "python3", "There is no jupyter nbconvert on the PATH that could run them."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newNewsRig(t, nil)
			r.onPath = tc.onPath
			for _, file := range tc.files {
				writeWorktreeFile(t, r.env.ws.WorktreeRoot, file, "")
			}
			out := r.call(t.Context(), "write_file", map[string]any{"path": tc.path, "content": strings.Replace(labOf("", "null|x = 1|"), `"name":"python3"`, `"name":"`+tc.kernel+`"`, 1)})
			if _, got, _ := strings.Cut(out, "in a new kernel. "); got != tc.want+"]" {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}
