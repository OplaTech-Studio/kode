package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A notebook that kode hands over as a lab is worth nothing when its first cell fails. Only
// the file tells whether that was seen: a program that runs the cells numbers them and
// leaves what they print there. So nothing is guessed from commands.

// lab is a notebook that the agent or a command of its own has made, until the user runs
// cells in it: from then on they know what ran, and have it open.
type lab struct {
	// left is the state and code the code in which a tool or a command of kode left it.
	left, code string
	// typed says that it was a tool: no run made the numbers in it.
	typed bool
	told  string // what the model has heard of its run
	// handedOver is the code of which the model heard it once more with its last answer.
	handedOver string
}

// notebookRun is what a notebook shows of its run.
type notebookRun struct {
	code   string // the sources of its code cells
	state  string // all that a run changes, with them
	cells  int    // that a run has to go through
	ran    bool   // some cell has been
	failed string // the cell that ended with an error, and with which
	whole  bool   // each was run once, from the first to the last, in a new kernel
	kernel string // as the notebook names it, "" for none
}

// Tags of cells: papermill adds the one cell, and nbclient leaves the others out or goes on
// behind their error.
const (
	tagInjected = "injected-parameters"
	tagSkipped  = "skip-execution"
	tagMayFail  = "raises-exception"
)

func readRun(path string, data []byte) (run notebookRun, ok bool) {
	if !isNotebook(path) {
		return run, false
	}
	nb, err := decodeNotebook(data)
	var more struct {
		Cells []struct {
			Count    *int `json:"execution_count"`
			Metadata struct {
				Tags      []string       `json:"tags"`
				Execution map[string]any `json:"execution"` // the times, as nbconvert keeps them
			} `json:"metadata"`
		} `json:"cells"`
		Metadata struct {
			Kernel struct {
				Name string `json:"name"`
			} `json:"kernelspec"`
		} `json:"metadata"`
	}
	if err != nil || json.Unmarshal(data, &more) != nil || len(more.Cells) != len(nb.Cells) {
		return run, false
	}
	run.kernel, run.whole = more.Metadata.Kernel.Name, true
	var code, state strings.Builder
	for i, c := range nb.Cells {
		m := more.Cells[i]
		if c.Type != "code" || strings.TrimSpace(string(c.Source)) == "" || slices.Contains(m.Metadata.Tags, tagSkipped) {
			continue
		}
		run.cells++
		run.ran = run.ran || m.Count != nil || len(c.Outputs) > 0
		run.whole = run.whole && m.Count != nil && *m.Count == run.cells
		for _, o := range c.Outputs {
			if o.ErrorName != "" && run.failed == "" && !slices.Contains(m.Metadata.Tags, tagMayFail) {
				run.failed = fmt.Sprintf("cell %d", i+1)
				if c.ID != "" {
					run.failed += " (id " + string(c.ID) + ")"
				}
				run.failed += " ended with " + ui.ClipOneLine(o.ErrorName, 60)
			}
		}
		if !slices.Contains(m.Metadata.Tags, tagInjected) {
			code.WriteString(hashOf(string(c.Source)))
		}
		shown, _ := json.Marshal([]any{m.Count, m.Metadata.Execution, c.Outputs}) // it came from JSON
		state.WriteString(hashOf(string(c.Source)) + hashOf(string(shown)))
	}
	run.code, run.state = hashOf(code.String()), hashOf(state.String())
	return run, true
}

const notRun = "not run"

// judge says what is missing in the run of the notebook key, or "". What was run once from
// the first to the last counts for the same code in every file, as nbconvert and papermill
// may leave the run in another one.
func (t *ReadTracker) judge(key string, run notebookRun) (missing string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	l := t.labs[key]
	switch {
	case run.cells == 0:
	case l != nil && l.typed && l.left == run.state, !run.whole && run.failed == "":
		if !t.ran[run.code] {
			missing = notRun
		}
	case run.failed != "":
		missing = run.failed
	default:
		t.ran[run.code] = true
	}
	if l != nil && missing == "" {
		l.told = ""
	}
	return missing
}

// labEdited notes that a tool of kode has changed the notebook name from was to now, and
// returns what the model has to hear of it. One that the user made is theirs.
func (s *sharedFSState) labEdited(ctx context.Context, name, key, was, now string) string {
	after, ok := readRun(name, []byte(now))
	if !ok {
		return ""
	}
	t := s.defaultTracker // a sub-agent writes for the session
	key = t.labKey(key)
	if before, ok := readRun(name, []byte(was)); ok {
		t.judge(key, before)
		t.dropTaken(key, before)
	}
	if was != "" && t.labOf(key) == nil {
		return s.stillShown(name, key)
	}
	t.keepLab(key, after, true)
	return s.labNews(ctx, name, key, after)
}

// stillShown tells the model, once for each message of the user, that kode has changed a
// notebook which is theirs. No notebook program looks whether the file has changed.
func (s *sharedFSState) stillShown(name, key string) string {
	t := s.defaultTracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.shown[key] {
		return ""
	}
	t.shown[key] = true
	return "[kode: an editor in which the user has " + ui.SingleLineTermSafe(filepath.ToSlash(name)) + " open still shows it as it was, and its next save would undo this change. " +
		"They have to load it again there first, and hear of that only from you.]"
}

// newTurn is called with each message of the user.
func (t *ReadTracker) newTurn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.shown)
}

// labKey is the key under which the notebook key is a lab, if it is one.
func (t *ReadTracker) labKey(key string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return spelled(t, t.labs, key)
}

func (t *ReadTracker) labOf(key string) *lab {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.labs[key]
}

// dropTaken forgets the lab key when run shows cells that somebody else has run in it. A
// reminder to run it in place would have kode write over the notebook that they have open.
func (t *ReadTracker) dropTaken(key string, run notebookRun) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if l := t.labs[key]; l != nil && run.ran && run.state != l.left {
		delete(t.labs, key)
	}
}

// keepLab notes in which state kode leaves the lab key.
func (t *ReadTracker) keepLab(key string, run notebookRun, typed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.labs[key] == nil {
		t.labs[key] = &lab{}
	}
	l := t.labs[key]
	l.typed = typed || l.typed && l.left == run.state
	l.left, l.code = run.state, run.code
}

// labNews tells of a lab that is not run, or that failed, once until that changes.
func (s *sharedFSState) labNews(ctx context.Context, name, key string, run notebookRun) string {
	missing := s.defaultTracker.judge(key, run)
	t := s.defaultTracker
	t.mu.Lock()
	l := t.labs[key]
	old := missing == "" || l == nil || l.told == missing
	if !old {
		l.told = missing
	}
	t.mu.Unlock()
	if old {
		return ""
	}
	return "[kode: " + s.aboutRun(ctx, name, run, missing) + "]"
}

// watchLabs returns what to call with the output of command after it has run: labNews of the
// notebooks that it has made, and of the labs that it has changed.
func (s *sharedFSState) watchLabs(ctx context.Context, command string) func(output string) (news string) {
	const ending = ".ipynb"
	t := s.defaultTracker
	there := map[string]bool{}
	if strings.Contains(command, ending) {
		for _, name := range s.namedFiles(command, s.ws.WorktreeRoot) {
			there[s.trackerKeyForRel(name)] = true
		}
	}
	started := time.Now().Add(-coarseClock)
	return func(output string) (news string) {
		look := func(path string, inCommand bool) (found bool) {
			target, data, run, found := s.runSince(ctx, path, started)
			if run == nil {
				return found
			}
			if target.name == "" { // it lies elsewhere, such as in $TMPDIR, and only its run counts
				t.judge("", *run)
				return found
			}
			key := t.labKey(target.trackerKey)
			t.judge(key, *run)
			l, now := t.labOf(key), knownAs(path, data)
			knownKey, k := t.knownOf(key)
			// One that only the output names may have been there: then it was run before.
			made := l == nil && k == nil && !there[key] && (inCommand || !run.ran)
			ours := made || l != nil && (!run.ran || l.code == run.code)
			ranHere := (run.whole || run.failed != "") && (k == nil || sameSources(k.cells, now.cells))
			if k != nil && (ours || ranHere) {
				t.replaceKnown(knownKey, k, now) // a run may end long after the command began
			}
			said := ""
			switch {
			case ours:
				t.keepLab(key, *run, false)
				said = s.labNews(ctx, target.name, key, *run)
			case ranHere && inCommand:
				said = s.stillShown(target.name, key)
			}
			if said != "" {
				news += "\n\n" + said
			}
			return found
		}
		named := func(word string) bool { return strings.Contains(word, ending) }
		spelledNames(command, named, func(name string) bool { return look(name, true) })
		spelledNames(output, named, func(name string) bool { return look(name, false) })
		return news
	}
}

// runSince reads the notebook path, if the agent may read it. run is nil for one that was
// last written before since, and found false where there is none.
func (s *sharedFSState) runSince(ctx context.Context, path string, since time.Time) (target resolvedReadTarget, data []byte, run *notebookRun, found bool) {
	if name, ok := s.fileName(path); ok { // most of a long list needs no closer look
		if info, err := s.lstat(name); err == nil && info.ModTime().Before(since) {
			return target, nil, nil, true
		}
	}
	target, ok := s.knownTarget(ctx, path)
	if !ok || !isNotebook(target.relInRoot) {
		return target, nil, nil, false
	}
	info, err := target.root.Stat(target.relInRoot)
	if err != nil || !info.Mode().IsRegular() {
		return target, nil, nil, false
	}
	if info.ModTime().Before(since) {
		return target, nil, nil, true
	}
	s.untilSaved(target, 0)
	data, failed := readRegularFileViaRoot(target, path)
	if failed != nil {
		return target, nil, nil, true
	}
	if r, ok := readRun(path, data); ok {
		run = &r
	}
	return target, data, run, true
}

// coarseClock is how much earlier than now the system may date a file that is written now.
const coarseClock = 10 * time.Millisecond

// UnrunNotebook names the lab that answer hands over, "" for none, and says what is missing
// in its run, once for the same code. A notebook of the user is none.
func (r *Registry) UnrunNotebook(ctx context.Context, answer string) (notebook, missing string) {
	if r == nil || r.fsState == nil {
		return "", ""
	}
	s, t := r.fsState, r.fsState.defaultTracker
	for _, name := range s.namedFiles(answer, s.ws.WorktreeRoot, s.ws.CWD) {
		key := t.labKey(s.trackerKeyForRel(name))
		if t.labOf(key) == nil {
			continue
		}
		_, _, run, _ := s.runSince(ctx, key, time.Time{})
		if run == nil {
			continue
		}
		lacks := t.judge(key, *run)
		t.dropTaken(key, *run)
		l := t.labOf(key)
		if l == nil {
			continue
		}
		notebook = cmp.Or(notebook, ui.SingleLineTermSafe(filepath.ToSlash(name)))
		t.mu.Lock()
		old := lacks == "" || l.handedOver == run.code
		if !old {
			l.handedOver, l.told = run.code, lacks
		}
		t.mu.Unlock()
		if !old {
			return notebook, s.aboutRun(ctx, name, *run, lacks)
		}
	}
	return notebook, ""
}

func (s *sharedFSState) aboutRun(ctx context.Context, name string, run notebookRun, missing string) string {
	shown := ui.SingleLineTermSafe(filepath.ToSlash(name))
	if missing != notRun {
		return shown + ": " + missing + " in its last run."
	}
	return shown + " shows no run of its code cells, as they are now, from the first to the last in a new kernel. " + s.wayToRun(ctx, name, run.kernel)
}

// wayToRun names a command that runs the notebook name here, or what is missing for one.
func (s *sharedFSState) wayToRun(ctx context.Context, name, kernel string) string {
	programs := []string{"jupyter", "jupyter-nbconvert"}
	command := func(jupyter string) string {
		file, _ := syntax.Quote(filepath.ToSlash(name), syntax.LangBash) // no name of a file has a NUL
		return "`" + jupyter + " nbconvert --to notebook --execute --inplace " + file + "`"
	}
	keeps := " and keeps what they print; one that trains or downloads for long does it then, too."
	if listens := s.sandboxStatus.Listens; s.contained(s.defaultAuth) && listens != nil && !listens(ctx) {
		keeps += ` It needs "network": true, as no command may open a port for a kernel on this system without it.`
	}
	env := s.pythonEnvOf(name)
	if env != "" && !slices.ContainsFunc(programs, func(p string) bool { _, err := s.lstat(filepath.Join(env, "bin", p)); return err != nil }) {
		return command(filepath.ToSlash(filepath.Join(env, "bin", "jupyter"))) + " runs them" + keeps
	}
	missing := slices.ContainsFunc(programs, func(p string) bool { _, err := s.lookPath(p); return err != nil })
	switch {
	case missing && env != "":
		return "There is no jupyter nbconvert that could run them, neither in " + filepath.ToSlash(env) + " nor on the PATH."
	case missing:
		return "There is no jupyter nbconvert on the PATH that could run them."
	case env != "" && (kernel == "" || strings.HasPrefix(kernel, "python")):
		return command("jupyter") + " runs them" + keeps + " It is the jupyter on the PATH, which may take another Python: " + filepath.ToSlash(env) + " has no nbconvert."
	}
	return command("jupyter") + " runs them" + keeps
}

// pythonEnvOf is the virtual environment that lies beside the file name or above it in the
// project, or "".
func (s *sharedFSState) pythonEnvOf(name string) string {
	for dir := filepath.Dir(name); ; dir = filepath.Dir(dir) {
		for _, env := range []string{".venv", "venv"} {
			if _, err := s.lstat(filepath.Join(dir, env, "pyvenv.cfg")); err == nil {
				return filepath.Join(dir, env)
			}
		}
		if s.isWholeDir(dir) || dir == filepath.Dir(dir) {
			return ""
		}
	}
}
