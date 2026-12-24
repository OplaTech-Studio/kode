package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// teamTree puts together what several agents change. Each works in a git
// worktree of its own; what one hands in goes into the result, one more
// worktree, and from there to the others before their next task. The states
// are git tree objects: nothing is committed and no branch moves.
type teamTree struct {
	app  *app
	name string // the first part of the names of its worktrees
	file string // where its record is kept for the next process, "" once closed

	mu     sync.Mutex
	record treeRecord
	locks  map[string]func() // of the worktrees that are open, by directory
}

// resultPlace ends the name of the worktree with the result. No agent can have
// it for a name.
const resultPlace = "result"

// treeRecordName is the name of the record in the directory of a team.
const treeRecordName = "worktrees.json"

// treeRecord is what a teamTree has to know after a restart.
type treeRecord struct {
	Result treePlace            `json:"result"`
	Places map[string]treePlace `json:"places"` // by the name of the agent
}

// treePlace is a worktree and the state of the result that it has.
type treePlace struct {
	Dir       string `json:"dir"`
	Branch    string `json:"branch"`
	StartHead string `json:"start_head"`
	Tree      string `json:"tree"`
	// Wrote are the files that its agent wrote with its tools, see Note.
	Wrote []string `json:"wrote,omitempty"`
}

// openTeamTree makes the result worktree at the last commit of the checkout, or
// opens the one that file tells of.
func (a *app) openTeamTree(ctx context.Context, name, file string) (*teamTree, error) {
	t := &teamTree{app: a, name: name, file: file, record: treeRecord{Places: map[string]treePlace{}}, locks: map[string]func(){}}
	record, err := readTreeRecord(file)
	switch {
	case err == nil:
		t.record = record
		if err := t.adopt(ctx, t.record.Result); err != nil {
			return nil, fmt.Errorf("the worktree with the team's result: %w", err)
		}
		if err := t.takeBack(ctx); err != nil {
			t.Suspend()
			return nil, fmt.Errorf("the worktree with the team's result: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	default:
		if t.record.Result, err = t.add(ctx, resultPlace); err != nil {
			return nil, err
		}
		if err := t.save(); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// maxTreeRecord bounds a record, which names every file that an agent wrote.
const maxTreeRecord = 64 << 20

func readTreeRecord(file string) (r treeRecord, err error) {
	raw, err := config.ReadRegularFileMax(file, maxTreeRecord)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Places == nil {
		return r, fmt.Errorf("the record of the team's worktrees in %s cannot be read: %w", file, cmp.Or(err, errors.New("it is empty")))
	}
	return r, nil
}

// takeBack makes the files of the result those that the record says. Kode may
// have been killed right after it put some there, and nobody has looked at
// them. The user can have changed them too, and gets to know how they come back.
func (t *teamTree) takeBack(ctx context.Context) error {
	p := t.record.Result
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return err
	}
	found, err := t.snapshot(ctx, wt)
	if err != nil {
		return err
	}
	made, err := t.changed(ctx, p.Tree, found)
	if err != nil {
		return err
	}
	back, err := t.changed(ctx, found, p.Tree)
	if err != nil {
		return err
	}
	back = slices.DeleteFunc(back, func(c treeChange) bool { // a repository in it is the user's, and its files are not in found
		return slices.ContainsFunc(made, func(m treeChange) bool { return m.path == c.path && m.mode == gitlinkMode })
	})
	if len(back) == 0 {
		return nil
	}
	if err := t.hold(ctx, found); err != nil {
		return err
	}
	if err := t.put(ctx, wt, p.Tree, back); err != nil {
		return err
	}
	t.say(fmt.Sprintf("the result of the team had changes that nobody handed in, as when kode is killed, and they were taken back: %s; git restore --source=%s -- <file> in %s brings one back",
		ui.ClipOneLine(strings.Join(pathsOf(back), ", "), 300), found, p.Dir))
	return nil
}

// say shows the user a line. It waits while a dialog is open, so nobody holds
// t.mu for it.
func (t *teamTree) say(text string) {
	if t.app.activity != nil {
		t.app.activity.Info(oneLineMax(text, maxWarningRunes))
	}
}

// take locks a worktree for this process and lets its agents work in it.
func (t *teamTree) take(wt taskWorktree) error {
	if t.locks[wt.dir] == nil {
		unlock, err := config.TryLockDir(wt.dir)
		if err != nil {
			return err
		}
		t.locks[wt.dir] = unlock
	}
	wt.managed = true
	t.app.taskWorktrees.Store(wt.dir, wt)
	return nil
}

// Suspend lets go of all worktrees, for the next process to go on.
func (t *teamTree) Suspend() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for dir := range t.locks {
		t.release(dir)
	}
}

func (t *teamTree) release(dir string) {
	if unlock := t.locks[dir]; unlock != nil {
		unlock()
		delete(t.locks, dir)
	}
}

// add makes a worktree at the last commit of the checkout. One that is there was
// made right before kode ended, and nobody has worked in it; a result with
// something in it is that of a team that is over.
func (t *teamTree) add(ctx context.Context, agentName string) (treePlace, error) {
	name := t.name + "-" + agentName
	dir := filepath.Join(t.app.Workspace.WorktreesDir, name)
	_, lErr := os.Lstat(dir)
	found := lErr == nil
	wt, err := t.app.openTaskWorktree(ctx, dir)
	if err == nil {
		wt.branch = "worktree-" + name
		wt.startHead, err = t.app.runGitIn(ctx, wt, "rev-parse", "HEAD")
	} else {
		wt, err = t.app.addWorktree(ctx, name, "HEAD")
	}
	if err == nil {
		err = t.take(wt)
	}
	if err != nil {
		return treePlace{}, err
	}
	p := treePlace{Dir: wt.dir, Branch: wt.branch, StartHead: wt.startHead}
	p.Tree, err = t.app.runGitIn(ctx, wt, "rev-parse", "HEAD^{tree}")
	if err == nil && found && agentName == resultPlace {
		tree, sErr := t.snapshot(ctx, wt)
		if err = sErr; err == nil && tree != p.Tree {
			err = fmt.Errorf("%s has the result of a team already", dir)
		}
	}
	return p, err
}

// adopt lets the session use a worktree that an earlier one made.
func (t *teamTree) adopt(ctx context.Context, p treePlace) error {
	wt, err := t.app.openTaskWorktree(ctx, p.Dir)
	if err != nil {
		return err
	}
	wt.branch, wt.startHead = p.Branch, p.StartHead
	return t.take(wt)
}

func (t *teamTree) save() error {
	if t.file == "" { // an agent is put away after the result
		return nil
	}
	raw, err := json.Marshal(t.record)
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(t.file, raw, 0o600)
}

// hold keeps a state from being pruned by git for as long as there is a record,
// in which an agent or a caller can still name it. A ref does that. This one is
// neither a branch nor a tag, and shows in no log, as it names a tree. The index
// or the HEAD of a worktree would hold one state only, and agents write the
// index.
func (t *teamTree) hold(ctx context.Context, tree string) error {
	_, err := t.app.runGit(ctx, "update-ref", t.refs()+tree, tree)
	return err
}

// refs is what the names of the refs begin with that hold the states.
func (t *teamTree) refs() string { return "refs/kode/" + t.name + "/" }

// letGo removes them.
func (t *teamTree) letGo(ctx context.Context) error {
	refs, err := t.app.runGit(ctx, "for-each-ref", "--format=delete %(refname)", t.refs())
	if err != nil || refs == "" {
		return err
	}
	_, err = t.app.rawGit(ctx, t.app.Workspace.WorktreeRoot, []string{"update-ref", "--stdin"}, []byte(refs+"\n"))
	return err
}

// Place returns the worktree of an agent, made on its first call, with what
// the others have handed in so far.
func (t *teamTree) Place(ctx context.Context, agentName string) (dir string, err error) {
	if agentName == resultPlace {
		return "", fmt.Errorf("no agent can be called %s, as the worktree with the result is", resultPlace)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.record.Places[agentName]
	if ok {
		if err := t.adopt(ctx, p); err != nil {
			return "", err
		}
	} else {
		if p, err = t.add(ctx, agentName); err != nil {
			return "", err
		}
		t.record.Places[agentName] = p
		if err := t.save(); err != nil {
			return "", err
		}
	}
	return p.Dir, t.updateLocked(ctx, agentName)
}

// mergeConflict says what an agent has to decide, because others changed the
// same files.
type mergeConflict []string

func (c mergeConflict) Error() string {
	return ui.TermSafe(strings.Join(c, "; ")) + ". Settle this, then try again"
}

// bothVersions is the entry of a mergeConflict for a file with marks.
func bothVersions(file string) string {
	return file + " was changed by others too: the file in your worktree now has both versions between <<<<<<< and >>>>>>>, put them together"
}

// Note records the files that an agent wrote with its tools. Git does not say
// which of the files that it ignores are work and which are only left over.
func (t *teamTree) Note(agentName string, wrote []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.record.Places[agentName]
	all := slices.Compact(slices.Sorted(slices.Values(slices.Concat(p.Wrote, wrote))))
	if !ok || slices.Equal(all, p.Wrote) {
		return nil
	}
	p.Wrote = all
	t.record.Places[agentName] = p
	return t.save()
}

// Update brings the worktree of an agent to the state of the result and keeps
// what the agent has not handed in.
func (t *teamTree) Update(ctx context.Context, agentName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.updateLocked(ctx, agentName)
}

func (t *teamTree) updateLocked(ctx context.Context, agentName string) error {
	p := t.record.Places[agentName]
	if p.Tree == t.record.Result.Tree {
		return nil
	}
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return err
	}
	theirs, err := t.changed(ctx, p.Tree, t.record.Result.Tree)
	if err != nil {
		return err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return err
	}
	changes, err := t.changed(ctx, p.Tree, own)
	if err != nil {
		return err
	}
	mine := map[string]treeChange{}
	for _, c := range changes {
		mine[c.path] = c
	}
	// An agent that is stopped meanwhile must not leave half of it behind.
	ctx = context.WithoutCancel(ctx)
	var take []treeChange
	var conflicts mergeConflict
	for _, c := range theirs {
		m, both := mine[c.path]
		if !both {
			take = append(take, c)
			continue
		}
		why, taken, err := t.settle(ctx, wt, p.Tree, m, c)
		if err != nil {
			return err
		}
		if taken {
			take = append(take, c)
		}
		if why != "" {
			conflicts = append(conflicts, why)
		}
	}
	if err := t.put(ctx, wt, t.record.Result.Tree, take); err != nil {
		return err
	}
	if err := t.setIndex(ctx, wt, t.record.Result.Tree); err != nil {
		return err
	}
	p.Tree = t.record.Result.Tree
	t.record.Places[agentName] = p
	if err := t.save(); err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return conflicts
	}
	return nil
}

// Submit hands in what the agent changed. may says which paths are its own; an
// agent without any (nil) hands in nothing, and what its commands left behind
// is taken back.
func (t *teamTree) Submit(ctx context.Context, agentName string, may func(path string) bool) (files []string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wt, err := t.worktree(t.record.Places[agentName].Dir)
	if err != nil {
		return nil, err
	}
	if may != nil {
		if err := t.updateLocked(ctx, agentName); err != nil {
			return nil, err
		}
	}
	p := t.record.Places[agentName]
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return nil, err
	}
	changes, err := t.changed(ctx, p.Tree, own)
	if err != nil || len(changes) == 0 {
		return nil, err
	}
	if i := slices.IndexFunc(changes, func(c treeChange) bool { return c.mode == gitlinkMode }); i >= 0 {
		return nil, fmt.Errorf("%s is a git repository of its own, and what is in it cannot be handed in; remove its git directory, or all of it", ui.TermSafe(changes[i].path))
	}
	if may == nil {
		back, err := t.changed(ctx, own, p.Tree)
		if err != nil {
			return nil, err
		}
		return nil, t.put(ctx, wt, p.Tree, back)
	}
	files = pathsOf(changes)
	if foreign := slices.DeleteFunc(slices.Clone(files), may); len(foreign) > 0 {
		return nil, fmt.Errorf("%s: changed in your worktree and not yours to change; put them back with git checkout -- <file>, or remove them, or ask the lead for them", ui.TermSafe(strings.Join(foreign, ", ")))
	}
	if open := t.unmerged(wt.dir, files); len(open) > 0 {
		return nil, mergeConflict(open)
	}
	result, err := t.worktree(t.record.Result.Dir)
	if err != nil {
		return nil, err
	}
	// The user gets the files that are in the result, whatever is recorded, so
	// an agent that is stopped now has handed in all or nothing.
	ctx = context.WithoutCancel(ctx)
	if err := t.hold(ctx, own); err != nil {
		return nil, err
	}
	if err := t.put(ctx, result, own, changes); err != nil {
		return nil, err
	}
	t.record.Result.Tree, p.Tree = own, own
	t.record.Places[agentName] = p
	_ = t.setIndex(ctx, wt, own) // it is handed in, whatever git shows the agent
	return files, t.save()
}

// unmerged says which files still have the marks of a merge.
func (t *teamTree) unmerged(dir string, files []string) (open []string) {
	for _, file := range files {
		raw, err := config.ReadRegularFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err == nil && (bytes.HasPrefix(raw, []byte("<<<<<<< ")) || bytes.Contains(raw, []byte("\n<<<<<<< "))) {
			open = append(open, bothVersions(file))
		}
	}
	return open
}

// Drop removes the worktree of an agent that has ended. One with changes that
// were not handed in stays, and the error says where.
func (t *teamTree) Drop(ctx context.Context, agentName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.record.Places[agentName]
	if !ok {
		return nil
	}
	if _, err := os.Lstat(p.Dir); errors.Is(err, os.ErrNotExist) {
		return t.removeLocked(ctx, agentName)
	}
	if err := t.nothingLeft(ctx, agentName, p); err != nil {
		t.release(p.Dir)
		return err
	}
	return t.removeLocked(ctx, agentName)
}

// nothingLeft is why the worktree of an agent has to stay, or nil.
func (t *teamTree) nothingLeft(ctx context.Context, agentName string, p treePlace) error {
	if err := t.adopt(ctx, p); err != nil { // its agent may not have begun again since kode did
		return fmt.Errorf("the worktree of %s at %s: %w", agentName, p.Dir, err)
	}
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return err
	}
	if left, err := t.changed(ctx, p.Tree, own); err != nil || len(left) > 0 {
		return errors.Join(err, fmt.Errorf("%s did not hand in all it changed; its worktree is kept at %s", agentName, p.Dir))
	}
	ignored, err := t.app.ignoredAmong(ctx, wt, p.Wrote)
	if err != nil {
		return err
	}
	if ignored != "" {
		return fmt.Errorf("git ignores files that %s wrote, so they are not in the result: %s; its worktree is kept at %s", agentName, ignored, p.Dir)
	}
	if filled, err := t.app.filledSubmodules(ctx, wt); err != nil || filled > 0 {
		return errors.Join(err, fmt.Errorf("%s worked with submodules; its worktree is kept at %s", agentName, p.Dir))
	}
	return nil
}

func (t *teamTree) removeLocked(ctx context.Context, agentName string) error {
	p := t.record.Places[agentName]
	t.release(p.Dir)
	if err := t.app.removeWorktree(ctx, p.Dir, p.Branch); err != nil {
		return err
	}
	t.app.purgeWorktreeIndexIfInitialized(ctx, p.Dir)
	delete(t.record.Places, agentName)
	return t.save()
}

// Close lets go of the result, and of the record. It returns the directory of
// the result when there is anything in it, and removes it otherwise.
func (t *teamTree) Close(ctx context.Context) (dir string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.record.Result
	t.release(p.Dir)
	base, err := t.app.runGit(ctx, "rev-parse", p.StartHead+"^{tree}")
	if err != nil {
		return p.Dir, err
	}
	if dir = p.Dir; base == p.Tree {
		dir, err = "", t.app.removeWorktree(ctx, p.Dir, p.Branch)
	}
	// The record goes first: one that names what git has pruned opens no more.
	file := t.file
	t.file = ""
	return dir, errors.Join(err, os.Remove(file), t.letGo(ctx))
}

func (t *teamTree) worktree(dir string) (taskWorktree, error) {
	kept, _ := t.app.taskWorktrees.Load(dir)
	wt, ok := kept.(taskWorktree)
	if !ok {
		return wt, fmt.Errorf("no worktree of the team at %q", dir)
	}
	return wt, nil
}

// snapshot writes the files of wt as a tree object, new ones included and those
// that git ignores left out. Its index stays as it is.
func (t *teamTree) snapshot(ctx context.Context, wt taskWorktree) (tree string, err error) {
	index, err := t.app.copyIndex(ctx, wt)
	if err != nil {
		return "", err
	}
	defer index.drop()
	if index.cut || index.unread > 0 {
		return "", errors.New("the worktree has too many new files, or some that cannot be read")
	}
	if _, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs("add", "--all", "--", "."), nil, index.env); err != nil {
		return "", err
	}
	res, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs("write-tree"), nil, index.env)
	return strings.TrimSpace(string(res.Stdout)), err
}

// setIndex makes tree the index of an agent's worktree. By it git shows the
// agent what it changed itself, and takes back that alone: with the index of the
// first commit, it would undo what others have handed in.
func (t *teamTree) setIndex(ctx context.Context, wt taskWorktree, tree string) error {
	if info, err := os.Lstat(filepath.Join(wt.gitDir, "index")); err == nil && info.Mode().IsRegular() {
		if _, err := t.app.runGitIn(ctx, wt, "read-tree", "--reset", tree); err == nil {
			return nil
		}
	}
	return t.newIndex(ctx, wt, tree)
}

// newIndex is setIndex where git cannot use what is there, or it is a link,
// through which git would write.
func (t *teamTree) newIndex(ctx context.Context, wt taskWorktree, tree string) error {
	for _, name := range []string{"index", "index.lock"} {
		if err := os.Remove(filepath.Join(wt.gitDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_, err := t.app.runGitIn(ctx, wt, "read-tree", tree)
	return err
}

// treeChange is a path that differs between two trees, with the mode and the
// object that it has in the second one; gone says that it is not there.
type treeChange struct {
	path, mode, blob string
	gone             bool
}

// gitlinkMode is the mode of a commit of another repository in a tree.
const gitlinkMode = "160000"

// isFile reports whether the path is a file, and no link.
func (c treeChange) isFile() bool { return strings.HasPrefix(c.mode, "100") }

func pathsOf(changes []treeChange) []string {
	paths := make([]string, len(changes))
	for i, c := range changes {
		paths[i] = c.path
	}
	return paths
}

// changed lists the paths in which two trees differ.
func (t *teamTree) changed(ctx context.Context, from, to string) ([]treeChange, error) {
	if from == to {
		return nil, nil
	}
	res, err := t.app.rawGit(ctx, t.app.Workspace.WorktreeRoot, []string{"diff-tree", "-r", "-z", "--no-renames", "--no-abbrev", "--raw", from, to}, nil)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, errors.New("the changes touch too many files")
	}
	fields := strings.Split(string(res.Stdout), "\x00") // modes, objects and a letter, then the path
	var out []treeChange
	for i := 0; i+1 < len(fields); i += 2 {
		about := strings.Fields(fields[i])
		if len(about) != 5 {
			return nil, fmt.Errorf("git diff-tree says %q", fields[i])
		}
		out = append(out, treeChange{path: fields[i+1], mode: about[1], blob: about[3], gone: about[4] == "D"})
	}
	return out, nil
}

// put makes the paths of wt what they are in tree.
func (t *teamTree) put(ctx context.Context, wt taskWorktree, tree string, changes []treeChange) error {
	root, err := os.OpenRoot(wt.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var list []byte
	for _, c := range changes {
		if !c.gone {
			list = append(append(list, c.path...), 0)
		} else if err := root.Remove(filepath.FromSlash(c.path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if len(list) == 0 {
		return nil
	}
	scratch, err := os.MkdirTemp("", "kode-tree-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	env := "GIT_INDEX_FILE=" + filepath.Join(scratch, "index")
	if _, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs("read-tree", tree), nil, env); err != nil {
		return err
	}
	_, err = t.app.rawGit(ctx, wt.dir, wt.gitArgs("checkout-index", "--force", "-z", "--stdin"), list, env)
	return err
}

// settle brings together what the agent (mine) and others (theirs) made of one
// path since base. why is what the agent has to decide on, "" when nothing is
// left to; take says that the worktree is to get what the others made of it. An
// agent that does not decide must not undo what others have handed in.
func (t *teamTree) settle(ctx context.Context, wt taskWorktree, base string, mine, theirs treeChange) (why string, take bool, err error) {
	switch {
	case mine == theirs:
		return "", false, nil
	case mine.gone:
		return mine.path + ", which you removed, was changed by others: it is back in your worktree with their change, remove it again only if that is to go too", true, nil
	case theirs.gone:
		return mine.path + ", which you changed, was removed by others: your worktree still has it, remove it unless it is needed after all", false, nil
	}
	clean, text, err := false, mine.isFile() && theirs.isFile(), error(nil)
	if text {
		clean, text, err = t.merge(ctx, wt, base, mine, theirs)
	}
	switch {
	case err != nil || clean:
		return "", false, err
	case !text:
		return fmt.Sprintf("%s was changed by others too and cannot be merged by lines: your worktree now has theirs, and git cat-file -p %s prints yours", mine.path, mine.blob), true, nil
	}
	return bothVersions(mine.path), false, nil
}

// merge puts what others did to a file into the one in wt, which the agent
// changed too. clean is false when both changed the same lines; the file then
// has both versions between marks. text is false, and the file as it was, when
// it has no lines to merge.
func (t *teamTree) merge(ctx context.Context, wt taskWorktree, base string, mine, theirs treeChange) (clean, text bool, err error) {
	dir, err := os.MkdirTemp("", "kode-merge-")
	if err != nil {
		return false, false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for name, object := range map[string]string{"yours": mine.blob, "before": base + ":" + mine.path, "others": theirs.blob} {
		res, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs("cat-file", "blob", object), nil)
		if err != nil && name != "before" { // which both may have made
			return false, false, err
		}
		if res.Truncated {
			return false, false, nil
		}
		if err := os.WriteFile(filepath.Join(dir, name), res.Stdout, 0o600); err != nil {
			return false, false, err
		}
	}
	res, err := t.app.spawnGit(ctx, dir, []string{"merge-file", "-p", "-L", "yours", "-L", "before", "-L", "others", "yours", "before", "others"}, nil)
	if err != nil {
		return false, false, err
	}
	if res.ExitCode < 0 || res.ExitCode > 127 || res.Truncated {
		return false, false, nil
	}
	root, err := os.OpenRoot(wt.dir)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = root.Close() }()
	return res.ExitCode == 0, true, root.WriteFile(filepath.FromSlash(mine.path), res.Stdout, 0o600)
}
