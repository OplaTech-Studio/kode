package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// teamTree puts together what several agents change. Each works in a git
// worktree of its own; what one hands in goes into the result, one more
// worktree, and from there to the others before their next task. The states
// are git tree objects: nothing is committed and no branch moves.
type teamTree struct {
	app  *app
	name string // the first part of the names of its worktrees
	dir  string // for what is kept about it
	file string // its record for the next process, there, "" once closed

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
	// Delivered is the state of the result that the user's checkout has got.
	Delivered string `json:"delivered,omitempty"`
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
func (a *app) openTeamTree(ctx context.Context, name, file string) (_ *teamTree, err error) {
	t := &teamTree{app: a, name: name, dir: filepath.Dir(file), file: file, record: treeRecord{Places: map[string]treePlace{}}, locks: map[string]func(){}}
	defer func() {
		if err != nil {
			t.Suspend() // or the next try finds the worktree in use
		}
	}()
	record, err := readTreeRecord(file)
	switch {
	case err == nil:
		t.record = record
		if err := t.adopt(ctx, t.record.Result); err != nil {
			return nil, fmt.Errorf("the worktree with the team's result: %w", err)
		}
		if err := t.takeBack(ctx); err != nil {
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

// worktreesOfTeams are the worktrees that the teams of this project have, which
// go on with them however long they waited.
func (a *app) worktreesOfTeams() (map[string]bool, error) {
	teams := filepath.Join(a.Workspace.ProjectStateDir, teamsDir)
	dirs, err := os.ReadDir(teams)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	had := map[string]bool{}
	for _, d := range dirs {
		record, err := readTreeRecord(filepath.Join(teams, d.Name(), treeRecordName))
		if errors.Is(err, os.ErrNotExist) {
			continue // the team is over, or no member needed a worktree
		}
		if err != nil {
			return nil, err
		}
		had[record.Result.Dir] = true
		for _, p := range record.Places {
			had[p.Dir] = true
		}
	}
	return had, nil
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
// made right before kode ended, and nobody has worked in it. That of an agent is
// made anew, as git may not have been done with it, and so is a result that git was
// killed at; any other with something in it is that of a team that is over.
func (t *teamTree) add(ctx context.Context, agentName string) (treePlace, error) {
	name := t.name + "-" + agentName
	dir := filepath.Join(t.app.Workspace.WorktreesDir, name)
	_, lErr := os.Lstat(dir)
	found := lErr == nil
	if found && (agentName != resultPlace || t.app.halfMade(ctx, dir)) {
		if err := t.clear(ctx, treePlace{Dir: dir, Branch: "worktree-" + name}); err != nil {
			return treePlace{}, err
		}
	}
	wt, err := t.app.openTaskWorktree(ctx, dir)
	if err == nil {
		wt.branch = "worktree-" + name
		wt.startHead, err = t.app.runGitIn(ctx, wt, gitRevParse, "HEAD")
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
	p.Tree, err = t.app.runGitIn(ctx, wt, gitRevParse, "HEAD^{tree}")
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
	if err != nil && t.openModes(p.Dir) == nil {
		wt, err = t.app.openTaskWorktree(ctx, p.Dir)
	}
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
// the others have handed in so far. One that is gone or that git cannot use any
// more is made anew.
func (t *teamTree) Place(ctx context.Context, agentName string) (dir string, err error) {
	if agentName == resultPlace {
		return "", fmt.Errorf("no agent can be called %s, as the worktree with the result is", resultPlace)
	}
	dir, lost, err := t.place(ctx, agentName)
	if lost != "" {
		t.say(lost)
	}
	return dir, err
}

func (t *teamTree) place(ctx context.Context, agentName string) (dir, lost string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p, ok := t.record.Places[agentName]; ok {
		err := t.adopt(ctx, p)
		if err == nil {
			_, err = t.updateLocked(ctx, agentName)
		}
		if _, conflict := errors.AsType[mergeConflict](err); err == nil || conflict {
			return p.Dir, "", err
		}
		if !t.isAtFault(ctx, err) {
			return "", "", err
		}
		if rErr := t.removeLocked(ctx, agentName); rErr != nil {
			return "", "", errors.Join(err, rErr)
		}
		lost = fmt.Sprintf("the worktree of %s could not be used any more and was made anew; what %s had not handed in is lost (%v)", agentName, agentName, err)
	}
	p, err := t.add(ctx, agentName)
	if err != nil {
		return "", lost, err
	}
	t.record.Places[agentName] = p
	if err := t.save(); err != nil {
		return "", lost, err
	}
	_, err = t.updateLocked(ctx, agentName)
	return p.Dir, lost, err
}

// isAtFault reports whether err is due to the worktree of one agent: git and the
// disk do for the result, and no other kode has the worktree.
func (t *teamTree) isAtFault(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, config.ErrLocked) {
		return false
	}
	wt, err := t.worktree(t.record.Result.Dir)
	if err == nil {
		_, err = t.snapshot(ctx, wt)
	}
	return err == nil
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

// ResultDir is the worktree with the result, and ResultTree its state.
func (t *teamTree) ResultDir() string { return t.record.Result.Dir }

// ResultTree names the state of the result; the name stays good.
func (t *teamTree) ResultTree() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.record.Result.Tree
}

// Delivered is the state of the result that the user's checkout has got, "" for none.
func (t *teamTree) Delivered() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.record.Delivered
}

// SetDelivered notes that the checkout has got state, also for the next process.
func (t *teamTree) SetDelivered(state string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.record.Delivered = state
	return t.save()
}

// Dir is the worktree of an agent, or "" when it has none.
func (t *teamTree) Dir(agentName string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.record.Places[agentName].Dir
}

// diffText shows what changed in the result since a state of it.
func (t *teamTree) diffText(ctx context.Context, since string) (string, error) {
	res, err := t.app.rawGit(ctx, t.app.Workspace.WorktreeRoot,
		[]string{"diff-tree", "-r", "-p", "--find-renames", "--no-color", "--no-ext-diff", "--no-textconv", since, t.ResultTree()}, nil)
	return string(res.Stdout), err
}

// Handed is what was handed in since a tree of an earlier call, "" for the beginning, all
// since the beginning, and the tree it is in now.
func (t *teamTree) Handed(ctx context.Context, since string) (changes, all gitChanges, tree string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wt, err := t.worktree(t.record.Result.Dir)
	if err == nil {
		all, err = t.app.changesSince(ctx, wt, t.record.Result.StartHead)
	}
	if changes = all; err == nil && since != "" {
		changes, err = t.app.changesSince(ctx, wt, since)
	}
	return changes, all, t.record.Result.Tree, err
}

// Fresh is Place with nothing in it but the state of the result.
func (t *teamTree) Fresh(ctx context.Context, agentName string) (dir string, err error) {
	if dir, err = t.Place(ctx, agentName); err != nil {
		if _, conflict := errors.AsType[mergeConflict](err); !conflict {
			return "", err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.resetLocked(ctx, agentName, true); err != nil {
		return "", err
	}
	// Files that git ignores are in no state of the tree, and nothing may count
	// on what another one left.
	wt, err := t.worktree(dir)
	if err == nil {
		_, err = t.app.runGitIn(ctx, wt, "clean", "-ffdXq")
	}
	return dir, err
}

// resetLocked takes back what the agent has not handed in. A git repository that
// it made may hold more than git shows here, and goes only with all.
func (t *teamTree) resetLocked(ctx context.Context, agentName string, all bool) error {
	p := t.record.Places[agentName]
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return err
	}
	made, err := t.changed(ctx, p.Tree, own)
	if err != nil {
		return err
	}
	for _, c := range made {
		if c.mode != gitlinkMode {
			continue
		}
		if !all {
			return fmt.Errorf("%s is a git repository of its own; it stays", ui.TermSafe(c.path))
		}
		if err := os.RemoveAll(filepath.Join(wt.dir, filepath.FromSlash(c.path))); err != nil {
			return err
		}
	}
	back, err := t.changed(ctx, own, p.Tree)
	if err != nil {
		return err
	}
	return t.put(ctx, wt, p.Tree, back)
}

// treeCheck is a command to run on the result.
type treeCheck struct {
	command   string
	network   bool
	forbidden []string
	// agreed is a command of the user's, which may use what is forbidden, and
	// asker on whose behalf they are asked about any other, nil when they were.
	agreed string
	asker  func(dir string) *tools.AgentContext
}

// check runs a command on the state of the result, in the OS sandbox and in a
// place of its own, so what it leaves behind reaches nobody.
func (t *teamTree) check(ctx context.Context, c treeCheck) (exitCode int, output string, err error) {
	dir, err := t.Fresh(ctx, checksPlace)
	if err != nil {
		return 0, "", err
	}
	wt, err := t.worktree(dir)
	if err != nil {
		return 0, "", err
	}
	// The code of the agents runs here too. Only what the user has a command use
	// is there for it.
	hidden, err := t.app.hiddenPaths(ctx, wt, slices.Concat(c.forbidden, t.app.Authorizer.DeniedPaths()), c.agreed)
	if err != nil {
		return 0, "", err
	}
	ws := t.app.Workspace
	ws.HiddenPaths = hidden
	ws.WorktreeRoot, ws.CWD, ws.GitWritePaths, ws.AddedDirs = dir, dir, nil, nil // it may change nothing else
	ws.TmpDir = ""                                                               // nor read the logs, which hold conversations
	run := tools.CheckCommand{Command: c.command, Workspace: ws, Network: c.network, Timeout: checkTimeout}
	if c.asker != nil {
		run.Asker = c.asker(dir)
	}
	exitCode, output, err = t.app.Tools.RunCheck(ctx, run)
	if exitCode != 0 && len(hidden) > 0 {
		output += "\n[forbidden files and the history of git are hidden from this command]"
	}
	return exitCode, output, err
}

// Update brings the worktree of an agent to the state of the result and keeps
// what the agent has not handed in. came are the files that others have changed.
func (t *teamTree) Update(ctx context.Context, agentName string) (came []string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.updateLocked(ctx, agentName)
}

func (t *teamTree) updateLocked(ctx context.Context, agentName string) (came []string, err error) {
	p := t.record.Places[agentName]
	if p.Tree == t.record.Result.Tree {
		return nil, nil
	}
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return nil, err
	}
	theirs, err := t.changed(ctx, p.Tree, t.record.Result.Tree)
	if err != nil {
		return nil, err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return nil, err
	}
	changes, err := t.changed(ctx, p.Tree, own)
	if err != nil {
		return nil, err
	}
	mine := map[string]treeChange{}
	for _, c := range changes {
		mine[c.path] = c
	}
	// An agent that is stopped meanwhile must not leave half of it behind.
	ctx = context.WithoutCancel(ctx)
	var take []treeChange
	var conflicts mergeConflict
	names := newNames(theirs)
	for _, c := range theirs {
		conflicts = append(conflicts, inTheWay(changes, c)...)
		m, both := mine[c.path]
		if !both {
			take = append(take, c)
			continue
		}
		why, taken, err := t.settle(ctx, wt, p.Tree, m, c)
		if err != nil {
			return nil, err
		}
		if taken {
			take = append(take, c)
		}
		if name := names[c.path]; why != "" && name != "" {
			why += "; it is " + name + " now, so bring your change there"
		}
		if why != "" {
			conflicts = append(conflicts, why)
		}
	}
	if err := t.put(ctx, wt, t.record.Result.Tree, take); err != nil {
		return nil, err
	}
	if err := t.setIndex(ctx, wt, t.record.Result.Tree); err != nil {
		return nil, err
	}
	p.Tree = t.record.Result.Tree
	t.record.Places[agentName] = p
	if err := t.save(); err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		return pathsOf(take), conflicts
	}
	return pathsOf(take), nil
}

// newNames are the names that files have now which changes only moved, by their old ones.
func newNames(changes []treeChange) map[string]string {
	made, names := map[string]string{}, map[string]string{}
	for _, c := range changes {
		if c.was == "000000" { // it was not there
			made[c.blob] = c.path
		}
	}
	for _, c := range changes {
		if name := made[c.fromBlob]; c.gone && name != "" {
			names[c.path] = name
		}
	}
	return names
}

// inTheWay says which files of an agent (mine) have to go for a path that others handed in (theirs): a
// file cannot be where a directory is. Git would take them away without a word.
func inTheWay(mine []treeChange, theirs treeChange) (why []string) {
	if theirs.gone {
		return nil
	}
	for _, m := range mine {
		if m.gone || m.path == theirs.path || !pathguard.LexicallyWithin(theirs.path, m.path) && !pathguard.LexicallyWithin(m.path, theirs.path) {
			continue
		}
		why = append(why, fmt.Sprintf("%s, which you made, cannot be there beside %s, which others handed in: your worktree now has theirs, and git cat-file -p %s prints yours, to put it elsewhere", m.path, theirs.path, m.blob))
	}
	return why
}

// notHandedIn is why a submission does not fit the bounds of its agent.
type notHandedIn []string

func (n notHandedIn) Error() string {
	return ui.TermSafe(strings.Join(n, "; ")) + ". Put it back with git checkout -- <file>, or remove it when it is new, and hand in the rest"
}

// Submit hands in what the agent changed. refuse says why a path is not its
// own; an agent that owns nothing (nil) hands in nothing, and what its commands
// left behind is taken back. A mergeConflict or notHandedIn is for the agent to
// resolve, and nothing was handed in then.
func (t *teamTree) Submit(ctx context.Context, agentName string, refuse func(path string) string) (files []string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wt, err := t.worktree(t.record.Places[agentName].Dir)
	if err != nil {
		return nil, err
	}
	if refuse == nil {
		return nil, t.resetLocked(ctx, agentName, false)
	}
	if _, err := t.updateLocked(ctx, agentName); err != nil {
		return nil, err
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
	files = pathsOf(changes)
	var foreign notHandedIn
	for _, c := range changes {
		if why := refuse(c.path); why != "" {
			foreign = append(foreign, why)
		} else if c.mode == gitlinkMode {
			foreign = append(foreign, c.path+" is a git repository of its own, and what is in it cannot be handed in: remove its git directory, or all of it")
		}
	}
	if len(foreign) > 0 {
		return nil, foreign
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

// PutBack undoes what the agent has done to some files.
func (t *teamTree) PutBack(ctx context.Context, agentName string, which func(path string) bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.record.Places[agentName]
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return err
	}
	back, err := t.changed(ctx, own, p.Tree)
	if err != nil {
		return err
	}
	return t.put(ctx, wt, p.Tree, slices.DeleteFunc(back, func(c treeChange) bool { return !which(c.path) }))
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

// leftWith says which worktrees stayed when their agents ended, in the middle of something
// or with work that could not be handed in, or returns "".
func (t *teamTree) leftWith() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var work []string
	for _, agentName := range slices.Sorted(maps.Keys(t.record.Places)) {
		work = append(work, fmt.Sprintf("that of %s (/worktrees %s shows it)", agentName, filepath.Base(t.record.Places[agentName].Dir)))
	}
	if len(work) == 0 {
		return ""
	}
	return ". Work that was not handed in is kept too: " + strings.Join(work, ", ")
}

// DropAll is Drop for every agent that still has a worktree.
func (t *teamTree) DropAll(ctx context.Context) (err error) {
	t.mu.Lock()
	names := slices.Sorted(maps.Keys(t.record.Places))
	t.mu.Unlock()
	for _, name := range names {
		err = errors.Join(err, t.Drop(ctx, name))
	}
	return err
}

// Unsubmitted lists the files that the agent has changed and not handed in.
func (t *teamTree) Unsubmitted(ctx context.Context, agentName string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.record.Places[agentName]
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return nil, err
	}
	own, err := t.snapshot(ctx, wt)
	if err != nil {
		return nil, err
	}
	changes, err := t.changed(ctx, p.Tree, own)
	return pathsOf(changes), err
}

// Ignored names files that git ignores and that the agent wrote with its tools,
// or is "".
func (t *teamTree) Ignored(ctx context.Context, agentName string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.record.Places[agentName]
	wt, err := t.worktree(p.Dir)
	if err != nil {
		return "", err
	}
	return t.app.ignoredAmong(ctx, wt, p.Wrote)
}

// IgnoredBelow is Ignored for all that is in some paths, whoever made it.
func (t *teamTree) IgnoredBelow(ctx context.Context, agentName string, owned []string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wt, err := t.worktree(t.record.Places[agentName].Dir)
	if err != nil || len(owned) == 0 {
		return "", err
	}
	args := []string{"ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z", "--"}
	for _, p := range owned {
		p = ":(top,glob)" + strings.ReplaceAll(p, "[", `\[`)
		args = append(args, p, p+"/**")
	}
	found, err := t.app.runGitIn(ctx, wt, args...)
	return ui.TermSafe(strings.ReplaceAll(strings.Trim(found, "\x00"), "\x00", ", ")), err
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
	left, err := t.changed(ctx, p.Tree, own)
	left = slices.DeleteFunc(left, func(c treeChange) bool { return pathguard.LexicallyWithin(scratchDir, c.path) }) // tried out, for nobody
	if err != nil || len(left) > 0 {
		return errors.Join(err, fmt.Errorf("%s did not hand in all it changed; its worktree is kept at %s", agentName, p.Dir))
	}
	ignored, err := t.app.ignoredAmong(ctx, wt, p.Wrote)
	if err != nil {
		return err
	}
	if ignored != "" {
		return fmt.Errorf("git ignores files that %s wrote, so they are not in the result: %s; its worktree is kept at %s", agentName, ignored, p.Dir)
	}
	if filled, err := t.app.filledSubmodules(ctx, wt); err != nil || len(filled) > 0 {
		return errors.Join(err, fmt.Errorf("%s worked with submodules; its worktree is kept at %s", agentName, p.Dir))
	}
	return nil
}

// Discard removes the worktree of an agent with all that was not handed in.
func (t *teamTree) Discard(ctx context.Context, agentName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.record.Places[agentName]; !ok {
		return nil
	}
	return t.removeLocked(ctx, agentName)
}

func (t *teamTree) removeLocked(ctx context.Context, agentName string) error {
	p := t.record.Places[agentName]
	t.release(p.Dir)
	if err := t.clear(ctx, p); err != nil {
		return err
	}
	t.app.purgeWorktreeIndexIfInitialized(ctx, p.Dir)
	delete(t.record.Places, agentName)
	return t.save()
}

// removeWorktreeFiles removes the directory of a worktree. It may be gone, and
// the one with all worktrees too.
func removeWorktreeFiles(dir string) error {
	root, err := os.OpenRoot(filepath.Dir(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(filepath.Base(dir))
}

// clear removes a worktree in whatever state it is, and its branch. Git gives up
// half way at a directory that a command made read-only, and then does not know
// the rest for a worktree. So the files go first, and what git has of it after.
func (t *teamTree) clear(ctx context.Context, p treePlace) error {
	mErr := t.openModes(p.Dir)
	if err := removeWorktreeFiles(p.Dir); err != nil {
		return fmt.Errorf("remove worktree %s: %w", p.Dir, errors.Join(err, mErr))
	}
	_ = os.Remove(t.ownIndex(p.Dir))
	if _, err := t.app.runGit(ctx, "worktree", "remove", gitForce, gitForce, p.Dir); err != nil {
		list, lErr := t.app.runGit(ctx, "worktree", "list", gitPorcelain)
		if lErr != nil || slices.ContainsFunc(parseWorktreeList(list), func(l listedWorktree) bool { return filepath.Base(l.path) == filepath.Base(p.Dir) }) {
			return err
		}
	}
	if _, err := t.app.runGit(ctx, gitRevParse, "--verify", "--quiet", gitRefPrefix+p.Branch); err != nil {
		return ctx.Err() // it is gone as well
	}
	_, err := t.app.runGit(ctx, "branch", "-D", p.Branch)
	return err
}

// openModes lets kode read and remove dir and all below it, whatever a command
// did to the modes. It follows no link.
func (t *teamTree) openModes(dir string) error {
	root, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), filepath.Base(dir), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		need := fs.FileMode(0o600)
		switch {
		case d.IsDir():
			need = 0o700
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Mode().Perm()&need == need {
			return err
		}
		return root.Chmod(path, info.Mode().Perm()|need)
	})
}

// Close lets go of the result, and of the record. It returns the directory of
// the result when there is anything in it, and removes it otherwise.
func (t *teamTree) Close(ctx context.Context) (dir string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.record.Result
	t.release(p.Dir)
	base, err := t.app.runGit(ctx, gitRevParse, p.StartHead+"^{tree}")
	if err != nil {
		return p.Dir, err
	}
	if dir = p.Dir; base == p.Tree {
		dir, err = "", t.clear(ctx, p)
	}
	// The record goes first: one that names what git has pruned opens no more.
	file := t.file
	t.file = ""
	_ = os.Remove(t.ownIndex(p.Dir))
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
// that git ignores left out. Its index stays as it is. What a command did to it
// so that git cannot read it all is undone first.
func (t *teamTree) snapshot(ctx context.Context, wt taskWorktree) (tree string, err error) {
	tree, all, err := t.writeTree(ctx, wt)
	if err == nil && all || ctx.Err() != nil {
		return tree, err
	}
	broken := err
	if err = t.openModes(wt.dir); err == nil && broken != nil {
		err = t.newIndex(ctx, wt, t.stateAt(wt.dir))
	}
	if err != nil {
		return "", errors.Join(broken, err)
	}
	tree, _, err = t.writeTree(ctx, wt)
	return tree, err
}

// stateAt is the state of the result that the worktree in dir has.
func (t *teamTree) stateAt(dir string) string {
	if dir == t.record.Result.Dir {
		return t.record.Result.Tree
	}
	for _, p := range t.record.Places {
		if p.Dir == dir {
			return p.Tree
		}
	}
	return "HEAD"
}

// setIndex makes tree the index of an agent's worktree. By it git shows the
// agent what it changed itself, and takes back that alone: with the index of the
// first commit, it would undo what others have handed in.
func (t *teamTree) setIndex(ctx context.Context, wt taskWorktree, tree string) error {
	if info, err := os.Lstat(filepath.Join(wt.gitDir, "index")); err == nil && info.Mode().IsRegular() {
		if _, err := t.app.runGitIn(ctx, wt, gitReadTree, "--reset", tree); err == nil {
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
	_, err := t.app.runGitIn(ctx, wt, gitReadTree, tree)
	return err
}

// ownIndex is the index by which kode looks at a worktree. An agent can write the
// one of its worktree, and could name objects there that it may not see.
func (t *teamTree) ownIndex(dir string) string {
	return filepath.Join(t.dir, filepath.Base(dir)+".index")
}

// writeTree is one try of snapshot. all is false when git warns: it leaves out
// what is in a directory that it cannot open, and does not fail.
func (t *teamTree) writeTree(ctx context.Context, wt taskWorktree) (tree string, all bool, err error) {
	index := t.ownIndex(wt.dir)
	_ = os.Remove(index + ".lock") // of a git that was killed, as nobody else uses it
	git := func(stdin []byte, args ...string) (procgroup.Result, error) {
		return t.app.rawGit(ctx, wt.dir, wt.gitArgs(args...), stdin, "GIT_INDEX_FILE="+index)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(index) // the next try begins with a new one
		}
	}()
	if _, err := os.Lstat(index); errors.Is(err, os.ErrNotExist) {
		if _, err := git(nil, gitReadTree, t.stateAt(wt.dir)); err != nil {
			return "", false, err
		}
	}
	added, err := git(nil, "add", "--all", "--verbose", "--", ".")
	if _, whole := os.Lstat(filepath.Join(wt.gitDir, "info", "sparse-checkout")); whole == nil {
		added, err = addOutside(wt.dir, git)
	}
	if err != nil {
		return "", false, err
	}
	var names []string
	for line := range strings.Lines(string(added.Stdout)) {
		if name, ok := strings.CutPrefix(strings.TrimSuffix(line, "'\n"), "add '"); ok {
			names = append(names, name)
		}
	}
	if links := t.app.standIns(ctx, wt, names); len(links) > 0 {
		if _, err := git(nil, append([]string{"update-index", "--force-remove", "--"}, links...)...); err != nil {
			return "", false, err
		}
	}
	res, err := git(nil, "write-tree")
	return strings.TrimSpace(string(res.Stdout)), len(added.Stderr) == 0, err
}

// addOutside adds the files in dir that are not part of a sparse checkout. Git add passes
// over them, and fails for new ones, after it has added the others. Those that are not there
// are not deleted.
func addOutside(dir string, git func(stdin []byte, args ...string) (procgroup.Result, error)) (procgroup.Result, error) {
	listed, err := git(nil, "ls-files", "-z", "--others", "--modified", "--exclude-standard")
	if err != nil {
		return listed, err
	}
	there := slices.DeleteFunc(namesIn(listed.Stdout), func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
		return err != nil
	})
	if len(there) == 0 {
		return procgroup.Result{}, nil
	}
	return git([]byte(strings.Join(there, "\x00")), "--config-env=core.sparseCheckout="+gitFalseEnv, "--literal-pathspecs", "add", "--verbose", "--pathspec-from-file=-", "--pathspec-file-nul")
}

// treeChange is a path that differs between two trees, with the mode and the
// object that it has in the second one; gone says that it is not there. was and
// fromBlob are those of the first one.
type treeChange struct {
	path, mode, blob string
	was, fromBlob    string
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
		out = append(out, treeChange{path: fields[i+1], mode: about[1], blob: about[3], was: strings.TrimPrefix(about[0], ":"), fromBlob: about[2], gone: about[4] == "D"})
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
	if _, err := t.app.rawGit(ctx, wt.dir, wt.gitArgs(gitReadTree, tree), nil, env); err != nil {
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
	file := filepath.FromSlash(mine.path)
	if err := root.WriteFile(file, res.Stdout, 0o600); err != nil || theirs.mode == theirs.was || mine.mode != mine.was {
		return res.ExitCode == 0, true, err
	}
	mode := fs.FileMode(0o644) // the others made a script of it that can be run, or took that back
	if theirs.mode == "100755" {
		mode = 0o755
	}
	return res.ExitCode == 0, true, root.Chmod(file, mode)
}
