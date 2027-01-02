package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// worktreeCleanupTimeout bounds git calls made after the task's context may
	// already be cancelled (Ctrl+C), so cleanup still runs but cannot hang.
	worktreeCleanupTimeout = 30 * time.Second
	// worktreeSweepAge is how old a leftover worktree must be before the sweep
	// considers it (Claude Code's cleanupPeriodDays default).
	worktreeSweepAge = 30 * 24 * time.Hour
	// halfMadeAge is after how long nobody makes a worktree any more that is not done.
	halfMadeAge = time.Hour
)

// The git arguments that the worktree and team tree commands pass, each of
// them a word git gives one meaning to.
const (
	// gitRevParse prints the object that a revision names.
	gitRevParse = "rev-parse"
	// gitReadTree replaces the index with what a tree holds.
	gitReadTree = "read-tree"
	// gitRefPrefix begins the full name of a local branch.
	gitRefPrefix = "refs/heads/"
	// gitPorcelain asks for the output that no git setting changes.
	gitPorcelain = "--porcelain"
	// gitForce overrides what git would otherwise refuse to remove or overwrite.
	gitForce = "--force"
)

// taskWorktree is a linked worktree of the main repository, with the admin
// dir git keeps for it (<common>/worktrees/<name>) and the common git dir.
type taskWorktree struct {
	dir    string
	gitDir string
	common string
	// branch was made for it at the commit startHead.
	branch, startHead string
	// managed marks one of a teamTree, which holds the lock on it and says when
	// it goes. Several agents may read in one.
	managed bool
}

// newGitWorktreeFactory gives each task sub-agent its own git worktree, the
// way Claude Code does: a new branch worktree-<name> checked out in
// ~/.kode/projects/<repo-id>/worktrees/<name>, outside the repository,
// branched from the default branch unless agent.worktree_base_ref is "head".
// A clean worktree with no new commits is removed when the task ends; one
// with work in it is kept and reported, and a sweep later removes leftovers
// that are old and have nothing in them. A resumed task gets the worktree it
// had, if that was kept.
func (a *app) newGitWorktreeFactory(approver tools.Approver) agent.WorktreeFactory {
	return func(ctx context.Context, agentName string, childAuth *agent.Authorizer, reopen string) (agent.ToolExecutor, string, func([]string) error, error) {
		wt, release, err := a.takeTaskWorktree(ctx, agentName, reopen)
		if err != nil {
			return nil, "", nil, err
		}
		var opened openedClosers
		fail := func(err error) (agent.ToolExecutor, string, func([]string) error, error) {
			defer release()
			_ = opened.Close()
			if reopen == "" {
				a.bestEffortRemoveWorktree(ctx, wt.dir, wt.branch)
			}
			return nil, "", nil, err
		}

		wtRoot, err := os.OpenRoot(wt.dir)
		if err != nil {
			return fail(fmt.Errorf("open worktree root: %w", err))
		}
		opened = append(opened, wtRoot)

		wtWS, err := a.worktreeSpace(ctx, wt, childAuth.ForbiddenPaths())
		if err != nil {
			return fail(err)
		}
		wtSubdir, wtSkills, err := a.worktreeRules(wt, wtWS, wtRoot, childAuth)
		if err != nil {
			return fail(err)
		}
		// Without an approver the servers that can run code of the repository
		// start only when the project was trusted for them before.
		wtLSP, err := lsp.NewManager(lsp.ManagerOptions{
			Config:        a.Config,
			Workspace:     wtWS,
			WorkspaceRoot: wtRoot,
			MainWorktree:  a.Workspace.WorktreeRoot,
		})
		if err != nil {
			return fail(err)
		}
		opened = append(opened, wtLSP)
		// Checkpoints stays nil so isolated worktree edits do not pollute the main session's rewind manifest.
		wtReg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config:              a.Config,
			Workspace:           wtWS,
			WorkspaceRoot:       wtRoot,
			Authorizer:          childAuth.WithWorktreeRoot(wtWS.WorktreeRoot),
			ReadTracker:         tools.NewReadTracker(),
			Selection:           a.toolSelection,
			Approver:            approver,
			SandboxStatus:       a.SandboxStatus,
			SelfExecutable:      a.SelfExecutable,
			Runner:              a.commandRunner,
			SubdirRules:         wtSubdir.LoadOnce,
			FileNotes:           a.factsOfFile,
			ScreenNote:          screenNote,
			OnHookWarning:       a.notice,
			PostEditDiagnostics: wtLSP.PostEditDiagnostics,
		})
		if err != nil {
			return fail(err)
		}
		opened = append(opened, wtReg)
		a.watchCalls(wtReg)
		dapApprover, _ := approver.(dap.Approver)
		wtDAP, err := dap.NewManager(dap.ManagerOptions{
			Config:           a.Config,
			Workspace:        wtWS,
			WorkspaceRoot:    wtRoot,
			Authorizer:       childAuth.WithWorktreeRoot(wtWS.WorktreeRoot),
			Approver:         dapApprover,
			SandboxStatus:    a.SandboxStatus,
			SelfExecutable:   a.SelfExecutable,
			OnApprovalNeeded: wtReg.NotifyApprovalNeeded,
			MainWorktree:     a.Workspace.WorktreeRoot,
		})
		if err != nil {
			return fail(err)
		}
		opened = append(opened, wtDAP)
		// Who works on a page has to see it. The browser starts with the first
		// page that is opened, and ends with the worktree.
		wtBrowser := a.newBrowser(wtWS, childAuth.WithWorktreeRoot(wtWS.WorktreeRoot), wtReg, approver)
		opened = append(opened, wtBrowser)
		for _, p := range []tools.Provider{
			lsp.NewProvider(wtLSP, a.Authorizer, wtReg.ChangeFiles), dap.NewProvider(wtDAP), browser.NewProvider(wtBrowser),
		} {
			if err := wtReg.RegisterProvider(ctx, p); err != nil {
				return fail(err)
			}
		}
		// Task worktrees keep their index local so experimental branch edits do not
		// overwrite the shared remote code index on kode server.
		wtIdx, err := a.attachCodeIndex(ctx, wtReg, wtWS, wtRoot, wtSubdir.LoadOnce, approver, false)
		if err != nil {
			return fail(err)
		}
		opened = append(opened, wtIdx)
		if err := errors.Join(wtReg.Register(wtSkills.NewTool()), a.attachMemoryTools(ctx, wtReg, approver)); err != nil {
			return fail(err)
		}

		cleanup := func(changed []string) error {
			defer release()
			if wt.managed {
				return opened.Close()
			}
			return a.finishTaskWorktree(ctx, wt, changed, opened.Close())
		}
		return agent.InWorktree(tools.AsAgentExecutor(wtReg), wtSkills.AutoSummaries, a.worktreeKeeper(wtReg, wtWS), a.notInWorktree(ctx, wt.startHead)), wt.dir, cleanup, nil
	}
}

// maxLeftBehind is how many directories notInWorktree names.
const maxLeftBehind = 6

// notInWorktree tells an agent what of the checkout is not in its worktree, which was made at the
// commit start: newer commits, what is not committed, and the directories that git ignores. The
// tests need some of these, such as that of the installed packages, and an agent does not know
// where the checkout is. It is "" when nothing is missing.
func (a *app) notInWorktree(ctx context.Context, start string) string {
	var missing []string
	if n, err := a.runGit(ctx, "rev-list", "--count", start+"..HEAD"); err == nil && n != "0" {
		missing = append(missing, n+" of the commits on its branch")
	}
	status, err := a.runGit(ctx, "status", gitPorcelain, "--untracked-files=normal", ignoreSubmoduleFiles)
	if names, _ := statusNames(status); err == nil && len(names) > 0 {
		missing = append(missing, "what is not committed there, in "+firstNames(names))
	}
	if dirs := a.ignoredDirs(ctx); len(dirs) > 0 {
		missing = append(missing, "the directories that git ignores: "+ui.TermSafe(strings.Join(dirs[:min(len(dirs), maxLeftBehind)], ", "))+
			". To run what needs one of these, such as the installed packages, put a link to it here")
	}
	if len(missing) == 0 {
		return ""
	}
	return "\n\n[This session works in " + ui.TermSafe(a.Workspace.WorktreeRoot) + ". That has what this worktree does not: " + strings.Join(missing, "; ") + ". You may read there; change nothing there.]"
}

// ignoredDirs are the directories of the checkout that git ignores, those at the top first,
// without caches.
func (a *app) ignoredDirs(ctx context.Context) (dirs []string) {
	res, err := a.rawGit(ctx, a.Workspace.WorktreeRoot, []string{"ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z"}, nil)
	if err != nil {
		return nil
	}
	for _, name := range namesIn(res.Stdout) {
		if dir, is := strings.CutSuffix(name, "/"); is && !strings.Contains(dir, "cache") {
			dirs = append(dirs, dir)
		}
	}
	all := slices.Clone(dirs)
	dirs = slices.DeleteFunc(dirs, func(dir string) bool { // git names those around it too, when nothing else is there
		return slices.ContainsFunc(all, func(other string) bool { return other != dir && pathguard.LexicallyWithin(dir, other) })
	})
	slices.SortStableFunc(dirs, func(x, y string) int { return strings.Count(x, "/") - strings.Count(y, "/") })
	return dirs
}

// worktreeKeeper is the keeper of an agent that works in ws. One with a log
// directory of its own could not read the file with what was replaced.
func (a *app) worktreeKeeper(reg *tools.Registry, ws config.WorkspacePaths) agent.Keeper {
	keeper := a.keeper(reg, nil)
	if ws.TmpDir != a.Workspace.TmpDir {
		keeper.Save = nil
	}
	return keeper
}

// worktreeSpace are the paths of an agent that works in wt.
func (a *app) worktreeSpace(ctx context.Context, wt taskWorktree, forbidden []string) (config.WorkspacePaths, error) {
	ws := a.Workspace
	ws.WorktreeRoot, ws.CWD = wt.dir, wt.dir
	ws.GitWritePaths, ws.GitIndexDir = wt.gitAccess(ws.AddedDirs)
	var err error
	ws.HiddenPaths, err = a.hiddenPaths(ctx, wt, forbidden, "")
	if len(forbidden) > 0 {
		// The logs hold conversations and output of agents that may read more.
		ws.TmpDir = filepath.Join(ws.TmpDir, filepath.Base(wt.dir))
	}
	return ws, err
}

// worktreeRules are the rules of directories and the skills for an agent in wt.
// What the agents of a team or a run have changed there gives no orders to the
// others: they get those of the user's checkout.
func (a *app) worktreeRules(wt taskWorktree, ws config.WorkspacePaths, root *os.Root, auth *agent.Authorizer) (*memory.SubdirTracker, *slash.Catalog, error) {
	auth = auth.WithWorktreeRoot(wt.dir)
	if wt.managed {
		ws, root = a.Workspace, a.WorkspaceRoot
	}
	rules, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{Workspace: ws, WorkspaceRoot: root, Authorizer: auth})
	if err != nil {
		return nil, nil, err
	}
	skills, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: a.Config, Workspace: ws, WorkspaceRoot: root})
	return rules, skills, err
}

// takeTaskWorktree returns a new worktree, or the one in reopen, that no other
// task and no other kode process uses until release.
func (a *app) takeTaskWorktree(ctx context.Context, agentName, reopen string) (wt taskWorktree, release func(), err error) {
	if reopen == "" {
		wt, err = a.addTaskWorktree(ctx, agentName)
	} else {
		wt, err = a.reopenTaskWorktree(ctx, reopen)
	}
	if err != nil || wt.managed {
		return wt, func() { /* there is no lock of kode's own to release */ }, err
	}
	if release, err = config.TryLockDir(wt.dir); err != nil {
		return wt, nil, fmt.Errorf("its worktree: %w", err)
	}
	return wt, release, nil
}

// addTaskWorktree makes the worktree of a new task.
func (a *app) addTaskWorktree(ctx context.Context, agentName string) (taskWorktree, error) {
	wt, err := a.addWorktree(ctx, fmt.Sprintf("%s-%d", agentName, time.Now().UnixMilli()), a.worktreeBaseRef(ctx))
	if err == nil {
		a.taskWorktrees.Store(wt.dir, wt)
	}
	return wt, err
}

// addWorktree makes a worktree called name, on a branch of its own at base. When
// that branch is there already, as after its worktree was deleted by hand, the
// worktree has what is on it. What was there before stays, also when this fails.
func (a *app) addWorktree(ctx context.Context, name, base string) (taskWorktree, error) {
	wtBase, err := a.worktreesDir()
	if err != nil {
		return taskWorktree{}, err
	}
	a.worktreeSweep.Do(func() { a.sweepWorktrees(ctx, wtBase) })

	wtDir := filepath.Join(wtBase, name)
	branch := "worktree-" + name
	ref, err := a.runGit(ctx, "for-each-ref", "--format=%(refname)", gitRefPrefix+branch)
	if err != nil {
		return taskWorktree{}, a.whyNoWorktree(ctx, err)
	}
	_, err = os.Lstat(wtDir)
	dirIsNew, branchIsNew := errors.Is(err, os.ErrNotExist), ref == ""
	add := []string{"worktree", "add", "-b", branch, wtDir, base}
	if !branchIsNew {
		if dirIsNew { // git may still have the directory in its list
			_, _ = a.runGit(ctx, "worktree", "remove", gitForce, wtDir)
		}
		add = []string{"worktree", "add", wtDir, branch}
	}
	fail := func(err error) (taskWorktree, error) {
		if dirIsNew {
			a.bestEffortRemoveWorktree(ctx, wtDir, "")
		}
		if branchIsNew {
			a.bestEffortRemoveWorktree(ctx, "", branch)
		}
		return taskWorktree{}, err
	}
	if _, err := a.runGit(ctx, add...); err != nil {
		return fail(a.whyNoWorktree(ctx, err))
	}
	wt, err := a.openTaskWorktree(ctx, wtDir)
	if err != nil {
		return fail(err)
	}
	wt.branch = branch
	if wt.startHead, err = a.runGitIn(ctx, wt, gitRevParse, "HEAD"); err != nil {
		return fail(err)
	}
	return wt, nil
}

// whyNoWorktree is err, or what to do in a project that git has nothing of yet: what git says
// itself, "invalid reference: HEAD", tells that to nobody.
func (a *app) whyNoWorktree(ctx context.Context, err error) error {
	if _, none := a.runGit(ctx, gitRevParse, "--verify", "--quiet", "HEAD"); none == nil || ctx.Err() != nil {
		return err
	}
	return errors.New("git has no commit in this project yet, and a worktree begins at one. Make the first commit, with git init before it where there is no repository, or do this without a worktree")
}

// reopenTaskWorktree returns the worktree a task of this session was given in
// dir, checked anew.
func (a *app) reopenTaskWorktree(ctx context.Context, dir string) (taskWorktree, error) {
	kept, _ := a.taskWorktrees.Load(dir)
	made, ok := kept.(taskWorktree)
	if !ok {
		return taskWorktree{}, fmt.Errorf("no task worktree %q", dir)
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return taskWorktree{}, errors.New("its worktree is gone, because it held no changes or was removed")
	}
	wt, err := a.openTaskWorktree(ctx, dir)
	if err != nil {
		return taskWorktree{}, err
	}
	wt.branch, wt.startHead, wt.managed = made.branch, made.startHead, made.managed
	return wt, nil
}

// maxHidden bounds how many places patterns may stand for in one checkout, and
// maxHiddenInAll how many the sandbox gets.
const (
	maxHidden      = 2000
	maxHiddenInAll = 5 * maxHidden
)

// hiddenPaths is where the sandbox has to hide what is forbidden: in the
// worktree, in every checkout of the repository, and all that git has stored,
// since any commit may hold it too. What the user has a command use, which names
// it, is not hidden from that command.
func (a *app) hiddenPaths(ctx context.Context, wt taskWorktree, forbidden []string, command string) (paths []string, err error) {
	if len(forbidden) == 0 {
		return nil, nil
	}
	words := commandWords(command)
	used := func(p string) bool { return namesPath(words, p) }
	roots, err := a.checkouts(ctx, wt)
	if err != nil {
		return nil, err
	}
	var plain, patterns []string
	for _, p := range forbidden {
		p = strings.TrimSuffix(p, "/**")
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			p = filepath.Join(a.Workspace.UserHomeDir, rest)
		}
		pattern := strings.ContainsAny(p, "*?")
		switch {
		case used(p):
		case filepath.IsAbs(p) && !pattern:
			paths = append(paths, p)
		case !filepath.IsLocal(p):
		case pattern:
			patterns = append(patterns, p)
		default:
			plain = append(plain, p)
		}
		if !strings.Contains(p, "/") && !used(p) { // a bare name counts in every directory
			patterns = append(patterns, "**/"+p)
		}
	}
	for _, root := range roots {
		for _, p := range plain {
			paths = append(paths, filepath.Join(root, p))
		}
		found, err := a.placesOf(ctx, root, patterns)
		if err != nil {
			return nil, err
		}
		paths = append(paths, found...)
		if len(found) > maxHidden || len(paths) > maxHiddenInAll {
			return nil, fmt.Errorf("the forbidden paths %s stand for too many places, counting all %d checkouts of the repository: name directories", strings.Join(forbidden, ", "), len(roots))
		}
	}
	if len(paths) > 0 && !slices.Contains(words, "git") {
		// Those of submodules are in modules.
		paths = append(paths, filepath.Join(wt.common, "objects"), filepath.Join(wt.common, "modules"))
	}
	return paths, nil
}

// checkouts are wt and all worktrees that git has of the repository.
func (a *app) checkouts(ctx context.Context, wt taskWorktree) ([]string, error) {
	out, err := a.runGit(ctx, "worktree", "list", gitPorcelain)
	if err != nil {
		return nil, fmt.Errorf("look for the checkouts of the repository: %w", err)
	}
	roots := []string{wt.dir, a.Workspace.WorktreeRoot}
	for _, w := range parseWorktreeList(out) {
		// Those below ~/.kode are hidden as a whole.
		if _, err := os.Stat(w.path); err == nil && !w.bare && !slices.Contains(roots, w.path) && !pathguard.LexicallyWithin(a.Workspace.HomeDir, w.path) {
			roots = append(roots, w.path)
		}
	}
	return roots, nil
}

// placesOf returns what is in root and matches patterns: files, and directories
// in place of all that is in them.
func (a *app) placesOf(ctx context.Context, root string, patterns []string) (places []string, err error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	args := []string{"ls-files", "-z", "--cached", "--others", "--"}
	for _, p := range patterns {
		p = ":(top,icase,glob)" + strings.ReplaceAll(p, "[", `\[`)
		args = append(args, p, p+"/**")
	}
	res, err := a.rawGit(ctx, root, args, nil)
	if err != nil {
		return nil, fmt.Errorf("look for forbidden files: %w", err)
	}
	if res.Truncated {
		return nil, fmt.Errorf("too many files are forbidden by %s: name their directory", strings.Join(patterns, ", "))
	}
	seen := map[string]bool{}
	for file := range strings.SplitSeq(string(res.Stdout), "\x00") {
		if file == "" {
			continue
		}
		place := matchedPart(strings.TrimSuffix(file, "/"), patterns)
		if !seen[place] {
			seen[place] = true
			places = append(places, filepath.Join(root, filepath.FromSlash(place)))
		}
	}
	return places, nil
}

// matchedPart is the first directory on the way to file that a pattern stands
// for, or file.
func matchedPart(file string, patterns []string) string {
	for i := range len(file) {
		if file[i] != '/' {
			continue
		}
		dir := strings.ToLower(file[:i]) // on macOS two spellings can be one file
		if slices.ContainsFunc(patterns, func(p string) bool { return textutil.CoversPath(strings.ToLower(p), dir) }) {
			return file[:i]
		}
	}
	return file
}

// commandWords are the words of a shell command, also those inside of quotes.
func commandWords(command string) []string {
	return strings.FieldsFunc(command, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("'\"`;|&()<>=$", r) })
}

// namesPath reports whether one of words is path or leads into it, with "./" or
// without.
func namesPath(words []string, path string) bool {
	return slices.ContainsFunc(words, func(word string) bool {
		_, below := pathguard.LexicalRel(path, strings.TrimPrefix(word, "./"))
		return below
	})
}

// finishTaskWorktree removes a task's worktree unless it holds work: changes,
// commits since it was made, or files that git ignores among those the task
// changed with its file tools. closeErr is reported along with the outcome.
func (a *app) finishTaskWorktree(ctx context.Context, wt taskWorktree, changed []string, closeErr error) error {
	stopped := ctx.Err() != nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), worktreeCleanupTimeout)
	defer cancel()
	why, err := a.workLeftIn(ctx, wt, changed)
	if err != nil {
		why = err.Error()
	}
	if why != "" {
		if stopped { // nobody may be there to read the answer of the agent, which says so otherwise
			a.notice(fmt.Sprintf("a sub-agent was stopped; what it has done is kept: /worktrees %s shows it", filepath.Base(wt.dir)))
		}
		return errors.Join(closeErr, fmt.Errorf("worktree kept at %s on branch %s: %s", wt.dir, wt.branch, why))
	}
	lost := a.ignoredResults(ctx, wt)
	if err := a.removeWorktree(ctx, wt.dir, wt.branch); err != nil {
		return errors.Join(closeErr, err)
	}
	a.purgeWorktreeIndexIfInitialized(ctx, wt.dir)
	if lost != "" {
		return errors.Join(closeErr, errors.New("gone with the worktree, as git ignores it: "+lost))
	}
	return closeErr
}

// caches are what programs make again by themselves.
var caches = regexp.MustCompile(`(?i)(?:^|/)(?:node_modules|vendor|target|\.venv|venv|[^/]*cache[^/]*|\.next|\.turbo|\.gradle|\.idea|\.vscode|\.ds_store|[^/]*\.(?:pyc|o|class|egg-info))/?$`)

// ignoredResults names what git ignores in wt and is no cache: a script may have written
// the results of hours there.
func (a *app) ignoredResults(ctx context.Context, wt taskWorktree) string {
	status, err := a.runGitIn(ctx, wt, "status", gitPorcelain, "--untracked-files=normal", "--ignored=traditional", ignoreSubmoduleFiles)
	if err != nil {
		return ""
	}
	var names []string
	for line := range strings.Lines(status) {
		if name, ignored := strings.CutPrefix(strings.TrimSpace(line), "!! "); ignored && !caches.MatchString(name) {
			names = append(names, name)
		}
	}
	return ui.ClipOneLine(ui.TermSafe(strings.Join(names, ", ")), 300)
}

// workLeftIn says what would be lost with the worktree, or returns "".
func (a *app) workLeftIn(ctx context.Context, wt taskWorktree, changed []string) (string, error) {
	open, _, err := a.openFilesIn(ctx, wt)
	if err != nil {
		return "", err
	}
	for _, ref := range []string{"HEAD", gitRefPrefix + wt.branch} {
		at, err := a.runGitIn(ctx, wt, gitRevParse, "--verify", ref)
		if err != nil {
			return "", err
		}
		if open > 0 || at != wt.startHead {
			return "it has uncommitted changes or new commits", nil
		}
	}
	ignored, err := a.ignoredAmong(ctx, wt, changed)
	if err != nil || ignored == "" {
		return "", err
	}
	return "it has files that git ignores: " + ignored, nil
}

// ignoredAmong names those of files that git ignores in wt, or returns "".
func (a *app) ignoredAmong(ctx context.Context, wt taskWorktree, files []string) (string, error) {
	args := []string{"--literal-pathspecs", "ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--"}
	for _, p := range files {
		if filepath.IsLocal(p) { // not in a directory the user added
			args = append(args, p)
		}
	}
	if args[len(args)-1] == "--" {
		return "", nil
	}
	found, err := a.runGitIn(ctx, wt, args...)
	return ui.TermSafe(strings.ReplaceAll(strings.Trim(found, "\x00"), "\x00", ", ")), err
}

// openFilesIn counts what is not committed in wt, whatever the user's git
// settings hide, and the paths that git ignores.
func (a *app) openFilesIn(ctx context.Context, wt taskWorktree) (open, ignored int, err error) {
	names, ignored, err := a.openNamesIn(ctx, wt)
	return len(names), ignored, err
}

// openNamesIn names what openFilesIn counts: the files, and the submodules that have some.
func (a *app) openNamesIn(ctx context.Context, wt taskWorktree) (names []string, ignored int, err error) {
	status, err := a.runGitIn(ctx, wt, "status", gitPorcelain, "--untracked-files=normal", "--ignored=traditional", ignoreSubmoduleFiles)
	if err != nil {
		return nil, 0, err
	}
	names, ignored = statusNames(status)
	names = without(names, a.standIns(ctx, wt, names))
	filled, err := a.filledSubmodules(ctx, wt)
	for _, name := range filled {
		names = append(names, name+"/")
	}
	return names, ignored, err
}

// standIns are those of names, which are new in wt, that are links in the place of a directory
// that git ignores in the checkout, such as that of the installed packages: an agent links it to
// run the tests, and a rule for a directory does not mean a link. In a patch it would keep the
// whole patch out of the checkout, where that directory is.
func (a *app) standIns(ctx context.Context, wt taskWorktree, names []string) []string {
	var links []byte
	for _, name := range names {
		if info, err := os.Lstat(filepath.Join(wt.dir, filepath.FromSlash(name))); err == nil && info.Mode().Type() == fs.ModeSymlink {
			links = append(append(links, name...), 0)
		}
	}
	if len(links) == 0 {
		return nil
	}
	checkout := a.Workspace.WorktreeRoot
	if inOwnWorktree(a.Workspace) { // a session that has one of kode's itself
		list, _ := a.runGit(ctx, "worktree", "list", gitPorcelain)
		if all := parseWorktreeList(list); len(all) > 0 {
			checkout = all[0].path
		}
	}
	res, err := a.spawnGit(ctx, checkout, []string{"check-ignore", "-z", "--stdin"}, links) // it runs no programs
	if err != nil {
		return nil
	}
	return namesIn(res.Stdout)
}

// namesIn are the names in what git prints with -z.
func namesIn(list []byte) []string {
	return strings.FieldsFunc(string(list), func(r rune) bool { return r == 0 })
}

// without is names but for those of left, in the same slice.
func without(names, left []string) []string {
	return slices.DeleteFunc(names, func(name string) bool { return slices.Contains(left, name) })
}

// statusNames reads what git status --porcelain prints.
func statusNames(status string) (names []string, ignored int) {
	for line := range strings.Lines(status) {
		how, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		if how == "!!" {
			ignored++
			continue
		}
		if _, now, renamed := strings.Cut(name, " -> "); renamed {
			name = now
		}
		names = append(names, strings.Trim(strings.TrimSpace(name), `"`))
	}
	return names, ignored
}

// worktreesDir returns ~/.kode/projects/<repo-id>/worktrees, created 0700.
// Living outside the repository, the checkouts never show in git status, and
// nothing a cloned tree or a sandboxed command writes can appear there.
func (a *app) worktreesDir() (string, error) {
	base := a.Workspace.WorktreesDir
	if strings.TrimSpace(base) == "" {
		return "", errors.New("task worktrees need a project state dir")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create worktrees dir: %w", err)
	}
	return base, nil
}

// worktreeBaseRef returns what a new worktree branches from: HEAD when
// agent.worktree_base_ref is "head", otherwise the remote's default branch,
// falling back to HEAD for a repository without one.
func (a *app) worktreeBaseRef(ctx context.Context) string {
	if a.Config.Agent.WorktreeBaseRef == "head" {
		return "HEAD"
	}
	ref, err := a.runGit(ctx, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	if err != nil || ref == "" {
		return "HEAD"
	}
	return ref
}

// commonGitDir returns the main repository's common git dir, symlinks resolved.
func (a *app) commonGitDir(ctx context.Context) (string, error) {
	common, err := a.runGit(ctx, gitRevParse, "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(common)
}

// openTaskWorktree accepts dir only when it is a linked worktree of the main
// repository by git's own records: its .git file names an admin dir in this
// repository's common git dir, and that admin dir points back at it. Every
// git command later run for it names that admin dir explicitly.
func (a *app) openTaskWorktree(ctx context.Context, dir string) (taskWorktree, error) {
	common, err := a.commonGitDir(ctx)
	if err != nil {
		return taskWorktree{}, err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return taskWorktree{}, err
	}
	gitDir, wtCommon, ok := config.LinkedWorktreeGitDir(resolved)
	if !ok || wtCommon != common {
		return taskWorktree{}, fmt.Errorf("%s is not a linked worktree of %s", dir, a.Workspace.WorktreeRoot)
	}
	return taskWorktree{dir: resolved, gitDir: gitDir, common: common}, nil
}

// halfMade reports whether git was killed while it made wt. It keeps a worktree locked until all
// files are there, and writes the index after them. Whoever took the files that are missing for
// deleted ones would delete them for the user.
func (wt taskWorktree) halfMade() bool {
	_, locked := os.Lstat(filepath.Join(wt.gitDir, "locked"))
	_, index := os.Lstat(filepath.Join(wt.gitDir, "index"))
	return locked == nil && errors.Is(index, os.ErrNotExist)
}

func (a *app) halfMade(ctx context.Context, dir string) bool {
	wt, err := a.openTaskWorktree(ctx, dir)
	return err == nil && wt.halfMade()
}

// gitAccess is what a command in the worktree may write of git: what a commit
// needs, or for an agent of a teamTree only the index in the directory index. It
// hands in its files and commits nothing, and with the shared refs its commands
// could move the branches of the user.
func (wt taskWorktree) gitAccess(addedDirs []string) (paths []string, index string) {
	if wt.managed {
		return nil, wt.gitDir
	}
	return wt.gitWritePaths(addedDirs), ""
}

// gitWritePaths lists the shared git metadata a commit in the worktree writes
// outside it: objects, refs, logs and the worktree's own admin dir. Paths are
// only granted when the common dir is named .git, because the sandbox rule
// that keeps hooks and config read-only matches on that name. What an added
// directory holds is left out: it is writable already, and a command could have
// swapped it for a link to anywhere.
func (wt taskWorktree) gitWritePaths(addedDirs []string) []string {
	if filepath.Base(wt.common) != ".git" {
		return nil
	}
	paths := []string{
		filepath.Join(wt.common, "objects"),
		filepath.Join(wt.common, "refs"),
		filepath.Join(wt.common, "logs"),
		wt.gitDir,
	}
	return slices.DeleteFunc(paths, func(p string) bool {
		return slices.ContainsFunc(addedDirs, func(dir string) bool { return pathguard.LexicallyWithin(dir, p) })
	})
}

// listedWorktree is one entry of `git worktree list --porcelain`.
type listedWorktree struct {
	path   string
	branch string
	bare   bool // the repository itself, without files
}

func parseWorktreeList(out string) []listedWorktree {
	var list []listedWorktree
	for line := range strings.SplitSeq(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			list = append(list, listedWorktree{path: p})
		} else if b, ok := strings.CutPrefix(line, "branch "); ok && len(list) > 0 {
			list[len(list)-1].branch = b
		} else if line == "bare" && len(list) > 0 {
			list[len(list)-1].bare = true
		}
	}
	return list
}

// sweepWorktrees removes leftover task worktrees (for example from a crash)
// older than worktreeSweepAge that hold no work: a clean status, no file that
// git ignores and no commit that is not also on another branch or a remote. It only considers those of
// keptWorktrees that are on their own worktree-<name> branch; a directory
// merely found on disk is never entered. Worktrees an older kode left in
// <repo>/.kode/worktrees are not swept, nor those that a team still has.
func (a *app) sweepWorktrees(ctx context.Context, wtBase string) {
	base, err := filepath.EvalSymlinks(wtBase)
	if err != nil {
		return
	}
	kept, err := a.keptWorktrees(ctx, base)
	if err != nil {
		return
	}
	needed, err := a.worktreesOfTeams()
	if err != nil {
		return
	}
	for _, wt := range kept {
		if wt.halfMade() && time.Since(wt.changed) > halfMadeAge {
			a.bestEffortRemoveWorktree(ctx, wt.dir, wt.branch)
			continue
		}
		if !wt.onBranch || time.Since(wt.changed) < worktreeSweepAge || needed[wt.dir] {
			continue
		}
		a.sweepWorktree(ctx, wt.taskWorktree)
	}
}

func (a *app) sweepWorktree(ctx context.Context, wt taskWorktree) {
	release, err := config.TryLockDir(wt.dir)
	if err != nil {
		return
	}
	defer release()
	_, _ = a.removeUnused(ctx, wt)
}

// removeUnused removes a worktree in which nothing is that is not elsewhere too,
// or says why it stays.
func (a *app) removeUnused(ctx context.Context, wt taskWorktree) (kept string, err error) {
	open, ignored, err := a.openFilesIn(ctx, wt)
	if err != nil {
		return "", err
	}
	commits, err := a.commitsOnlyIn(ctx, wt)
	if err != nil {
		return "", err
	}
	if open+ignored+commits > 0 {
		return held(open, commits, 0, ignored), nil
	}
	if err := a.removeWorktree(ctx, wt.dir, wt.branch); err != nil {
		return "", err
	}
	a.purgeWorktreeIndexIfInitialized(ctx, wt.dir)
	return "", nil
}

// commitsOnlyIn counts the commits of wt that no other branch and no remote has.
func (a *app) commitsOnlyIn(ctx context.Context, wt taskWorktree) (int, error) {
	out, err := a.runGitIn(ctx, wt, "rev-list", "--count", "HEAD", gitRefPrefix+wt.branch, "--not",
		"--exclude="+wt.branch, "--branches", "--remotes")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// keptWorktree is a task worktree found on disk.
type keptWorktree struct {
	taskWorktree
	name string
	// onBranch is false when its files are no longer those of its own branch.
	onBranch bool
	changed  time.Time
}

// keptWorktrees lists the task worktrees in base, which has its symlinks
// resolved: those the main repository's git lists and openTaskWorktree
// accepts.
func (a *app) keptWorktrees(ctx context.Context, base string) ([]keptWorktree, error) {
	out, err := a.runGit(ctx, "worktree", "list", gitPorcelain)
	if err != nil {
		return nil, err
	}
	var kept []keptWorktree
	for _, e := range parseWorktreeList(out) {
		dir, err := filepath.EvalSymlinks(e.path)
		if err != nil || filepath.Dir(dir) != base {
			continue
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		wt, err := a.openTaskWorktree(ctx, dir)
		if err != nil {
			continue
		}
		name := filepath.Base(dir)
		wt.branch = "worktree-" + name
		kept = append(kept, keptWorktree{taskWorktree: wt, name: name, onBranch: e.branch == gitRefPrefix+wt.branch, changed: info.ModTime()})
	}
	return kept, nil
}

func (a *app) purgeWorktreeIndexIfInitialized(ctx context.Context, wtDir string) {
	if a.StateDB == nil || strings.TrimSpace(a.Workspace.StateDBPath) == "" {
		return
	}
	if _, err := os.Stat(a.Workspace.StateDBPath); err != nil {
		return
	}
	_ = codeindex.NewStore(a.StateDB).PurgeWorktree(ctx, wtDir)
}

// removeWorktree removes the worktree and deletes its branch, both from the
// main repository.
func (a *app) removeWorktree(ctx context.Context, wtDir, branch string) error {
	if _, err := a.runGit(ctx, "worktree", "remove", gitForce, wtDir); err != nil {
		return fmt.Errorf("remove worktree %s: %w", wtDir, err)
	}
	if _, err := a.runGit(ctx, "branch", "-D", branch); err != nil {
		return fmt.Errorf("delete branch %s: %w", branch, err)
	}
	_ = os.Remove(a.appliedPath(filepath.Base(wtDir))) // there is one only when something was applied
	return nil
}

// runGit runs git in the main repository (see gitSafetyArgs) and returns
// trimmed stdout.
func (a *app) runGit(ctx context.Context, args ...string) (string, error) {
	return a.execGit(ctx, a.Workspace.WorktreeRoot, args)
}

// runGitIn runs git for a task worktree with its admin dir and working tree
// named explicitly, so nothing inside the worktree decides which repository
// or config git uses.
func (a *app) runGitIn(ctx context.Context, wt taskWorktree, args ...string) (string, error) {
	return a.execGit(ctx, wt.dir, wt.gitArgs(args...))
}

func (wt taskWorktree) gitArgs(args ...string) []string {
	return append([]string{"--git-dir=" + wt.gitDir, "--work-tree=" + wt.dir}, args...)
}

func (a *app) execGit(ctx context.Context, dir string, args []string) (string, error) {
	res, err := a.rawGit(ctx, dir, args, nil)
	return strings.TrimSpace(string(res.Stdout)), err
}

// bestEffortRemoveWorktree removes the worktree and the branch, "" for none, that
// something made which failed, often after ctx was cancelled.
func (a *app) bestEffortRemoveWorktree(ctx context.Context, wtDir, branch string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), worktreeCleanupTimeout)
	defer cancel()
	if wtDir != "" { // one that git was stopped at is still locked, which takes the word twice
		_, _ = a.runGit(cctx, "worktree", "remove", gitForce, gitForce, wtDir)
	}
	if branch != "" {
		_, _ = a.runGit(cctx, "branch", "-D", branch)
	}
}

// cwdGitTimeout bounds the one git status /cwd runs.
const cwdGitTimeout = 3 * time.Second

// gitStatus reads the branch and the number of changed files of the
// session's worktree for /cwd with one bounded `git status` (gitSafetyArgs
// apply); ok is false outside a git repository, where nothing runs.
func (a *app) gitStatus(ctx context.Context) (slash.GitStatus, bool, error) {
	if _, err := os.Lstat(filepath.Join(a.Workspace.WorktreeRoot, ".git")); err != nil {
		return slash.GitStatus{}, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	out, err := a.runGit(ctx, "status", gitPorcelain, "--branch", ignoreSubmoduleFiles)
	if err != nil {
		return slash.GitStatus{}, false, err
	}
	return parseGitStatus(out), true, nil
}

// parseGitStatus reads `git status --porcelain --branch`: the "## " header
// names the branch, every other line is one changed file.
func parseGitStatus(out string) slash.GitStatus {
	var st slash.GitStatus
	for line := range strings.SplitSeq(out, "\n") {
		if head, ok := strings.CutPrefix(line, "## "); ok {
			st.Branch = gitBranchFromHeader(head)
			continue
		}
		if strings.TrimSpace(line) != "" {
			st.Changed++
		}
	}
	return st
}

func gitBranchFromHeader(head string) string {
	if strings.HasPrefix(head, "HEAD (no branch)") {
		return "detached HEAD"
	}
	head = strings.TrimPrefix(head, "No commits yet on ")
	head = strings.TrimPrefix(head, "Initial commit on ")
	if i := strings.Index(head, "..."); i >= 0 {
		head = head[:i]
	}
	if i := strings.IndexByte(head, ' '); i >= 0 {
		head = head[:i]
	}
	return head
}
