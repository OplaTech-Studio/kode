package main

import (
	"bytes"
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
	file string // where its record is kept for the next process

	mu     sync.Mutex
	record treeRecord
	unlock func() // of the result
}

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
}

// openTeamTree makes the result worktree at the last commit of the checkout, or
// opens the one that file tells of.
func (a *app) openTeamTree(ctx context.Context, name, file string) (*teamTree, error) {
	t := &teamTree{app: a, name: name, file: file, record: treeRecord{Places: map[string]treePlace{}}}
	raw, err := config.ReadRegularFile(file)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &t.record); err != nil {
			return nil, fmt.Errorf("the record of the team's worktrees: %w", err)
		}
		if err := t.adopt(ctx, t.record.Result); err != nil {
			return nil, fmt.Errorf("the worktree with the team's result: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	default:
		if t.record.Result, err = t.add(ctx, "result"); err != nil {
			return nil, err
		}
		if err := t.save(); err != nil {
			return nil, err
		}
	}
	if t.unlock, err = config.TryLockDir(t.record.Result.Dir); err != nil {
		return nil, err
	}
	return t, nil
}

// add makes a worktree at the last commit of the checkout. One that is there was
// made right before kode ended, and nobody has worked in it.
func (t *teamTree) add(ctx context.Context, agentName string) (treePlace, error) {
	name := t.name + "-" + agentName
	wt, err := t.app.openTaskWorktree(ctx, filepath.Join(t.app.Workspace.WorktreesDir, name))
	if err == nil {
		wt.branch = "worktree-" + name
		wt.startHead, err = t.app.runGitIn(ctx, wt, "rev-parse", "HEAD")
		t.app.taskWorktrees.Store(wt.dir, wt)
	} else {
		wt, err = t.app.addWorktree(ctx, name, "HEAD")
	}
	if err != nil {
		return treePlace{}, err
	}
	p := treePlace{Dir: wt.dir, Branch: wt.branch, StartHead: wt.startHead}
	p.Tree, err = t.app.runGitIn(ctx, wt, "rev-parse", "HEAD^{tree}")
	return p, err
}

// adopt lets the session use a worktree that an earlier one made.
func (t *teamTree) adopt(ctx context.Context, p treePlace) error {
	wt, err := t.app.openTaskWorktree(ctx, p.Dir)
	if err != nil {
		return err
	}
	wt.branch, wt.startHead = p.Branch, p.StartHead
	t.app.taskWorktrees.Store(wt.dir, wt)
	return nil
}

func (t *teamTree) save() error {
	raw, err := json.Marshal(t.record)
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(t.file, raw, 0o600)
}

// Place returns the worktree of an agent, made on its first call, with what
// the others have handed in so far.
func (t *teamTree) Place(ctx context.Context, agentName string) (dir string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.record.Places[agentName]
	if _, err := os.Lstat(p.Dir); ok && errors.Is(err, os.ErrNotExist) {
		ok = false // it held nothing when kode ended, so it was removed
	}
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

// mergeConflict names the files that an agent and others changed in the same
// lines.
type mergeConflict []string

func (c mergeConflict) Error() string {
	return ui.TermSafe(strings.Join(c, ", ")) + " was changed by others too: the file in your worktree now has both versions between <<<<<<< and >>>>>>>. Put them together, then try again"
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
	mine, err := t.changed(ctx, p.Tree, own)
	if err != nil {
		return err
	}
	var take []treeChange
	var conflicts mergeConflict
	for _, c := range theirs {
		if !slices.Contains(pathsOf(mine), c.path) {
			take = append(take, c)
			continue
		}
		clean, err := t.merge(ctx, wt, c.path, p.Tree, own, t.record.Result.Tree)
		if err != nil {
			return err
		}
		if !clean {
			conflicts = append(conflicts, c.path)
		}
	}
	if err := t.put(ctx, wt, t.record.Result.Tree, take); err != nil {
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
	if may == nil {
		back, err := t.changed(ctx, own, p.Tree)
		if err != nil {
			return nil, err
		}
		return nil, t.put(ctx, wt, p.Tree, back)
	}
	changes, err := t.changed(ctx, p.Tree, own)
	if err != nil || len(changes) == 0 {
		return nil, err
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
	if err := t.put(ctx, result, own, changes); err != nil {
		return nil, err
	}
	t.record.Result.Tree, p.Tree = own, own
	t.record.Places[agentName] = p
	return files, t.save()
}

// unmerged lists the files that still have the marks of a merge.
func (t *teamTree) unmerged(dir string, files []string) (open []string) {
	for _, file := range files {
		raw, err := config.ReadRegularFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err == nil && (bytes.HasPrefix(raw, []byte("<<<<<<< ")) || bytes.Contains(raw, []byte("\n<<<<<<< "))) {
			open = append(open, file)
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
		delete(t.record.Places, agentName)
		return t.save()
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
	if err := t.app.removeWorktree(ctx, p.Dir, p.Branch); err != nil {
		return err
	}
	t.app.purgeWorktreeIndexIfInitialized(ctx, p.Dir)
	delete(t.record.Places, agentName)
	return t.save()
}

// Close lets go of the result. It returns its directory when there is anything
// in it, and removes it otherwise.
func (t *teamTree) Close(ctx context.Context) (dir string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unlock()
	p := t.record.Result
	base, err := t.app.runGit(ctx, "rev-parse", p.StartHead+"^{tree}")
	if err != nil || base != p.Tree {
		return p.Dir, err
	}
	return "", errors.Join(t.app.removeWorktree(ctx, p.Dir, p.Branch), os.Remove(t.file))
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

// treeChange is a path that differs between two trees; gone says that the
// second one does not have it.
type treeChange struct {
	path string
	gone bool
}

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
	res, err := t.app.rawGit(ctx, t.app.Workspace.WorktreeRoot, []string{"diff-tree", "-r", "-z", "--no-renames", "--name-status", from, to}, nil)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, errors.New("the changes touch too many files")
	}
	fields := strings.Split(string(res.Stdout), "\x00") // a letter, then its path
	var out []treeChange
	for i := 0; i+1 < len(fields); i += 2 {
		out = append(out, treeChange{path: fields[i+1], gone: fields[i] == "D"})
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

// merge puts what others did to a file into the one in wt, which the agent
// changed too. It reports false when both changed the same lines; the file then
// has both versions between marks, or the agent's alone where marks make no
// sense.
func (t *teamTree) merge(ctx context.Context, wt taskWorktree, path string, base, own, theirs string) (clean bool, err error) {
	dir, err := os.MkdirTemp("", "kode-merge-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	names := []string{"yours", "before", "others"}
	content := map[string][]byte{}
	for i, tree := range []string{own, base, theirs} {
		res, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs("cat-file", "blob", tree+":"+path), nil)
		if err != nil && names[i] != "before" {
			return false, nil // one of them removed it
		}
		if res.Truncated {
			return false, nil
		}
		content[names[i]] = res.Stdout
		if err := os.WriteFile(filepath.Join(dir, names[i]), res.Stdout, 0o600); err != nil {
			return false, err
		}
	}
	if bytes.Equal(content["yours"], content["others"]) {
		return true, nil
	}
	args := []string{"merge-file", "-p", "-L", "yours", "-L", "before", "-L", "others", names[0], names[1], names[2]}
	res, err := t.app.spawnGit(ctx, dir, args, nil)
	if err != nil {
		return false, err
	}
	if res.ExitCode < 0 || res.ExitCode > 127 || res.Truncated { // it is no text
		return false, nil
	}
	root, err := os.OpenRoot(wt.dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return res.ExitCode == 0, root.WriteFile(filepath.FromSlash(path), res.Stdout, 0o600)
}
