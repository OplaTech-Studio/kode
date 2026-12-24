package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// changesPrompter is the part of the terminal that shows a diff and asks what
// to do with it (*ui.Prompter).
type changesPrompter interface {
	CanAnswer() bool
	Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error)
	Confirm(ctx context.Context, question string) (bool, error)
	ViewArtifact(ctx context.Context, src ui.ArtifactSource, review bool) (ui.ArtifactDecision, error)
}

// changesUI shows changes in git to the user, /worktrees those a task left in
// its worktree, and gives the agent the user's comments on them.
type changesUI struct {
	app      *app
	prompter changesPrompter
	session  *agent.Session
	active   *activeSession
	now      func() time.Time
}

func newChangesUI(u *artifactUI) *changesUI {
	return &changesUI{app: u.app, prompter: u.prompter, session: u.session, active: u.active, now: u.now}
}

const worktreesUsage = "usage: /worktrees [name | apply <name> | commits <name> | remove <name>]"

// worktrees is /worktrees: the worktrees tasks left, to look at one and apply
// it to the checkout, take its commits, or remove it.
func (u *changesUI) worktrees(ctx context.Context, args string) (string, error) {
	kept, err := u.app.worktreesWithWork(ctx)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(args)
	if len(kept) == 0 && len(fields) < 2 {
		return "no task worktrees; a task that works in its own worktree and changes files there leaves one", nil
	}
	switch len(fields) {
	case 0:
		if !u.prompter.CanAnswer() {
			return u.listWorktrees(kept), nil
		}
		return u.pickWorktree(ctx, kept)
	case 1:
		wt, err := findWorktree(kept, fields[0])
		if err != nil {
			return "", err
		}
		return u.openWorktree(ctx, wt)
	case 2:
		act := u.worktreeAction(strings.ToLower(fields[0]))
		if act == nil {
			break
		}
		wt, err := findWorktree(kept, fields[1])
		if err != nil {
			return "", err
		}
		if !u.prompter.CanAnswer() {
			return "", errors.New("changing the checkout or a worktree needs a terminal to confirm it")
		}
		if wt.busy != "" {
			return "", fmt.Errorf("%s (/bashes kill %s stops it)", wt.detail(u.now()), wt.busy)
		}
		return act(ctx, wt)
	}
	return "", errors.New(worktreesUsage)
}

func (u *changesUI) worktreeAction(verb string) func(context.Context, workedWorktree) (string, error) {
	switch verb {
	case "apply":
		return u.applyWorktree
	case "commits":
		return u.takeCommits
	case "remove":
		return u.removeWorktree
	}
	return nil
}

// workedWorktree is a kept worktree and what it holds beyond the commit it
// was made at.
type workedWorktree struct {
	keptWorktree
	start   string
	commits int
	// open counts the files with changes that are not committed.
	open int
	// broken is why git could not say what it holds; it can still be removed.
	broken error
	// busy is the background task that works in it, or "".
	busy string
}

func (wt workedWorktree) detail(now time.Time) string {
	if wt.busy != "" {
		return wt.busy + " is still working in it"
	}
	if wt.broken != nil {
		return "cannot be read: " + ui.TermSafe(wt.broken.Error())
	}
	return fmt.Sprintf("%d %s · %d uncommitted %s · %s", wt.commits, plural(wt.commits, "commit", "commits"),
		wt.open, plural(wt.open, "file", "files"), ago(wt.changed, now))
}

// worktreesWithWork lists the task worktrees of this repository.
func (a *app) worktreesWithWork(ctx context.Context) ([]workedWorktree, error) {
	if _, err := os.Lstat(filepath.Join(a.Workspace.WorktreeRoot, ".git")); err != nil {
		return nil, errors.New("this is not a git repository")
	}
	base, err := filepath.EvalSymlinks(a.Workspace.WorktreesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	kept, err := a.keptWorktrees(ctx, base)
	if err != nil {
		return nil, err
	}
	out := make([]workedWorktree, len(kept))
	for i, wt := range kept {
		out[i], err = a.workIn(ctx, wt)
		out[i].broken = err
		for _, t := range a.Subagents.BackgroundTasks() {
			if t.Running && filepath.Base(t.Worktree) == wt.name {
				out[i].busy = t.Name
			}
		}
	}
	return out, nil
}

// workIn finds out what wt holds. Its branch was made at the first commit of
// the branch's reflog; without one, its history left that of the checkout
// where the two still agree.
func (a *app) workIn(ctx context.Context, wt keptWorktree) (workedWorktree, error) {
	w := workedWorktree{keptWorktree: wt}
	made, err := a.runGitIn(ctx, wt.taskWorktree, "reflog", "show", "--format=%H", "--no-show-signature", "refs/heads/"+wt.branch)
	if err != nil || made == "" {
		if made, err = a.runGit(ctx, "rev-parse", "HEAD"); err != nil {
			return w, err
		}
	}
	made = made[strings.LastIndexByte(made, '\n')+1:]
	if w.start, err = a.runGitIn(ctx, wt.taskWorktree, "merge-base", made, "HEAD"); err != nil {
		return w, err
	}
	count, err := a.runGitIn(ctx, wt.taskWorktree, "rev-list", "--count", w.start+"..HEAD")
	if err != nil {
		return w, err
	}
	if w.commits, err = strconv.Atoi(count); err != nil {
		return w, err
	}
	status, err := a.runGitIn(ctx, wt.taskWorktree, "status", "--porcelain")
	w.open = parseGitStatus(status).Changed
	return w, err
}

// findWorktree matches name exactly, or as the start of one name only.
func findWorktree(kept []workedWorktree, name string) (workedWorktree, error) {
	var hits []workedWorktree
	for _, wt := range kept {
		if wt.name == name {
			return wt, nil
		}
		if strings.HasPrefix(wt.name, name) {
			hits = append(hits, wt)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return workedWorktree{}, fmt.Errorf("%d task worktrees are named %q (/worktrees lists them)", len(hits), ui.TermSafe(name))
}

func (u *changesUI) listWorktrees(kept []workedWorktree) string {
	var b strings.Builder
	b.WriteString("task worktrees:")
	for _, wt := range kept {
		fmt.Fprintf(&b, "\n  %s  %s", ui.TermSafe(wt.name), wt.detail(u.now()))
	}
	b.WriteString("\n/worktrees <name> prints its diff")
	return b.String()
}

func (u *changesUI) pickWorktree(ctx context.Context, kept []workedWorktree) (string, error) {
	items := make([]ui.PickItem, len(kept))
	for i, wt := range kept {
		items[i] = ui.PickItem{Label: wt.name, Note: wt.detail(u.now())}
	}
	idx, ok, err := u.prompter.Pick(ctx, "Task worktrees", items)
	if err != nil || !ok {
		return "", ignoreInterrupt(err)
	}
	return u.openWorktree(ctx, kept[idx])
}

// ignoreInterrupt takes Ctrl+C in a dialog as leaving the command.
func ignoreInterrupt(err error) error {
	if errors.Is(err, ui.ErrInputInterrupted) {
		return nil
	}
	return err
}

// openWorktree shows the diff of wt, then asks what to do with it.
func (u *changesUI) openWorktree(ctx context.Context, wt workedWorktree) (string, error) {
	if wt.broken != nil {
		return "", wt.broken
	}
	changes, err := u.app.changesSince(ctx, wt.taskWorktree, wt.start)
	if err != nil {
		return "", err
	}
	if len(changes.files) == 0 && !u.prompter.CanAnswer() {
		return ui.TermSafe(wt.name) + " changes nothing", nil
	}
	var said string
	if len(changes.files) > 0 {
		if said, err = u.show(ctx, "worktree "+wt.name, changes); err != nil || !u.prompter.CanAnswer() {
			return said, err
		}
	}
	if wt.busy != "" {
		return strings.TrimPrefix(said+"\n"+wt.detail(u.now())+"; it can be applied when the task is done", "\n"), nil
	}
	type action struct {
		item ui.PickItem
		run  func() (string, error)
	}
	var actions []action
	if len(changes.files) > 0 {
		actions = append(actions, action{
			ui.PickItem{Label: "Apply it to the checkout", Note: "as uncommitted changes"},
			func() (string, error) { return u.apply(ctx, wt, changes) },
		})
	}
	if wt.commits > 0 && wt.open == 0 {
		actions = append(actions, action{
			ui.PickItem{Label: fmt.Sprintf("Take its %d %s", wt.commits, plural(wt.commits, "commit", "commits")), Note: "git cherry-pick on the checkout's branch"},
			func() (string, error) { return u.cherryPick(ctx, wt) },
		})
	}
	actions = append(actions,
		action{ui.PickItem{Label: "Remove the worktree", Note: "with its branch"}, func() (string, error) { return u.removeWorktree(ctx, wt) }},
		action{ui.PickItem{Label: "Leave it"}, func() (string, error) { return "", nil }})
	items := make([]ui.PickItem, len(actions))
	for i, a := range actions {
		items[i] = a.item
	}
	idx, ok, err := u.prompter.Pick(ctx, wt.name+" · "+changes.summary(), items)
	if err != nil || !ok {
		return said, ignoreInterrupt(err)
	}
	did, err := actions[idx].run()
	return strings.TrimPrefix(said+"\n"+did, "\n"), err
}

// show opens changes in the viewer; without a terminal it returns them as
// text. The comments the user leaves go to the agent with the next message.
func (u *changesUI) show(ctx context.Context, name string, changes gitChanges) (string, error) {
	if !u.prompter.CanAnswer() {
		return ui.TermSafe(name+" · "+changes.summary()) + "\n\n" + ui.TermSafe(changes.text), nil
	}
	src := ui.NewDiffSource(name, changes.summary(), changes.text)
	if _, err := u.prompter.ViewArtifact(ctx, src, false); err != nil {
		return "", ignoreInterrupt(err)
	}
	comments, err := src.Comments()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	n := 0
	for _, c := range comments {
		if c.Resolved {
			continue
		}
		n++
		fmt.Fprintf(&b, "\n- %s\n%s\n  %s", changes.fileAt(c.LineStart), indentLines(c.Quote, "  > "), strings.ReplaceAll(c.Body, "\n", "\n  "))
	}
	if n == 0 {
		return "", nil
	}
	u.tell(ctx, "diff_comments", fmt.Sprintf("The user commented on the diff of %s:%s", name, b.String()))
	return fmt.Sprintf("%d %s for kode with your next message", n, plural(n, "comment", "comments")), nil
}

func indentLines(s, indent string) string {
	return indent + strings.ReplaceAll(s, "\n", "\n"+indent)
}

// tell gives the agent text with the next message.
func (u *changesUI) tell(ctx context.Context, tag, text string) {
	u.session.AddUserContext("<" + tag + ">\n" + text + "\n</" + tag + ">")
	u.active.saveBestEffort(ctx, u.app, u.session)
}

// confirmed asks before doing something typed as a command.
func (u *changesUI) confirmed(ctx context.Context, question string, do func() (string, error)) (string, error) {
	yes, err := u.prompter.Confirm(ctx, question)
	if err != nil || !yes {
		return "cancelled", ignoreInterrupt(err)
	}
	return do()
}

func (u *changesUI) applyWorktree(ctx context.Context, wt workedWorktree) (string, error) {
	if wt.broken != nil {
		return "", wt.broken
	}
	changes, err := u.app.changesSince(ctx, wt.taskWorktree, wt.start)
	if err != nil {
		return "", err
	}
	if len(changes.files) == 0 {
		return "", fmt.Errorf("%s changes nothing", ui.TermSafe(wt.name))
	}
	question := fmt.Sprintf("Apply %s (%s) to the checkout, uncommitted?", ui.TermSafe(wt.name), changes.summary())
	return u.confirmed(ctx, question, func() (string, error) { return u.apply(ctx, wt, changes) })
}

// apply puts changes into the files of the checkout, all of them or none.
func (u *changesUI) apply(ctx context.Context, wt workedWorktree, changes gitChanges) (string, error) {
	if changes.cut {
		return "", errors.New("the changes are too large to apply as one patch; commit them in the worktree and take the commits")
	}
	if _, err := u.app.rawGit(ctx, u.app.Workspace.WorktreeRoot, []string{"apply", "--whitespace=nowarn", "-"}, changes.patch); err != nil {
		return "", fmt.Errorf("the changes do not fit the files of the checkout, which are as they were: %w", err)
	}
	u.tell(ctx, "worktree_update", fmt.Sprintf("The user applied the changes of task worktree %s to the checkout, uncommitted.", wt.name))
	return fmt.Sprintf("✓ applied %s · /worktrees remove %s when you are done with it", changes.summary(), ui.TermSafe(wt.name)), nil
}

func (u *changesUI) takeCommits(ctx context.Context, wt workedWorktree) (string, error) {
	if wt.broken != nil {
		return "", wt.broken
	}
	if wt.commits == 0 {
		return "", fmt.Errorf("%s has no commits of its own; apply takes its changes", ui.TermSafe(wt.name))
	}
	if wt.open > 0 {
		return "", fmt.Errorf("%s has uncommitted changes, which commits would leave behind; apply takes everything", ui.TermSafe(wt.name))
	}
	question := fmt.Sprintf("Take the %d %s of %s onto the checkout's branch?", wt.commits, plural(wt.commits, "commit", "commits"), ui.TermSafe(wt.name))
	return u.confirmed(ctx, question, func() (string, error) { return u.cherryPick(ctx, wt) })
}

// cherryPick puts the commits of wt on the branch of the checkout, all of
// them or none. It needs a checkout without changes, which going back after a
// conflict could lose.
func (u *changesUI) cherryPick(ctx context.Context, wt workedWorktree) (string, error) {
	a := u.app
	head, err := a.runGitIn(ctx, wt.taskWorktree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	status, err := a.runGit(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return "", err
	}
	if status != "" || a.pickUnderWay(ctx) {
		return "", errors.New("the checkout has uncommitted changes; commit them first, or apply the worktree instead")
	}
	if _, err := a.runGit(ctx, "cherry-pick", "--ff", wt.start+".."+head); err != nil {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), worktreeCleanupTimeout)
		defer cancel()
		if a.pickUnderWay(stop) {
			if _, abortErr := a.runGit(stop, "cherry-pick", "--abort"); abortErr != nil {
				return "", errors.Join(err, fmt.Errorf("going back failed: %w", abortErr))
			}
		}
		return "", fmt.Errorf("the commits do not fit the checkout's branch, which is as it was: %w", err)
	}
	u.tell(ctx, "worktree_update", fmt.Sprintf("The user put the commits of task worktree %s on the branch of the checkout.", wt.name))
	return fmt.Sprintf("✓ took %d %s · /worktrees remove %s when you are done with it", wt.commits, plural(wt.commits, "commit", "commits"), ui.TermSafe(wt.name)), nil
}

// pickUnderWay reports a cherry-pick in the checkout that is not finished.
func (a *app) pickUnderWay(ctx context.Context) bool {
	_, err := a.runGit(ctx, "rev-parse", "--quiet", "--verify", "CHERRY_PICK_HEAD")
	return err == nil
}

func (u *changesUI) removeWorktree(ctx context.Context, wt workedWorktree) (string, error) {
	question := fmt.Sprintf("Remove %s for good, with its branch (%s)?", ui.TermSafe(wt.name), wt.detail(u.now()))
	return u.confirmed(ctx, question, func() (string, error) {
		if err := u.app.removeWorktree(ctx, wt.dir, wt.branch); err != nil {
			return "", err
		}
		u.app.purgeWorktreeIndexIfInitialized(ctx, wt.dir)
		return "removed " + ui.TermSafe(wt.name), nil
	})
}
