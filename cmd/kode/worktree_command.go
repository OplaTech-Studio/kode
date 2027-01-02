package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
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

// changesUI shows changes to the user, /diff those of the checkout and
// /worktrees those a task left in its worktree, and gives the agent the
// user's comments on them.
type changesUI struct {
	app      *app
	prompter changesPrompter
	session  *agent.Session
	active   *activeSession
	now      func() time.Time
	next     *string // that of artifactUI
}

func newChangesUI(u *artifactUI) *changesUI {
	return &changesUI{app: u.app, prompter: u.prompter, session: u.session, active: u.active, now: u.now, next: u.next}
}

const worktreesUsage = "usage: /worktrees [name | apply <name> | commits <name> | remove <name>]"

// worktrees is /worktrees: the worktrees tasks left, to look at one and apply
// it to the checkout, take its commits, or remove it.
func (u *changesUI) worktrees(ctx context.Context, args string) (string, error) {
	kept, err := u.app.worktreesWithWork(ctx)
	if err != nil {
		return "", err
	}
	verb, rest, _ := strings.Cut(strings.Join(strings.Fields(args), " "), " ")
	act := u.worktreeAction(strings.ToLower(verb))
	if len(kept) == 0 && (act == nil || rest == "") {
		return "no copies of " + u.app.home() + "; a session or a task that works in a copy of its own leaves one when it has changed files there", nil
	}
	switch {
	case verb == "" && !u.prompter.CanAnswer():
		return u.listWorktrees(kept), nil
	case verb == "":
		return u.pickWorktree(ctx, kept)
	case act == nil || rest == "":
		wt, err := findWorktree(kept, strings.TrimSpace(verb+" "+rest))
		if err != nil && rest != "" {
			err = errors.New(worktreesUsage)
		}
		if err != nil {
			return "", err
		}
		return u.openWorktree(ctx, wt)
	}
	wt, err := findWorktree(kept, rest)
	if err != nil {
		return "", err
	}
	if !u.prompter.CanAnswer() {
		return "", errors.New("this changes files, which needs a terminal to confirm it")
	}
	if wt.busy != "" {
		return "", fmt.Errorf("%s (/bashes kill %s stops it)", wt.inTheWay(), wt.busy)
	}
	if wt.locked {
		return "", errors.New(strings.TrimSuffix(wt.inTheWay()+"; "+wt.whenFree(), "; "))
	}
	return act(ctx, wt)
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
	// open counts the files with changes that are not committed, ignored the
	// paths that git ignores, and aside the commits of its branch that its
	// files are not at.
	open, ignored, aside int
	// broken is why git could not say what it holds; it can still be removed.
	broken error
	// busy is the background task that works in it, or "". locked says that it
	// is one of another kode session.
	busy   string
	locked bool
	// session is the background session that the worktree is of, if one is, and kept says that its
	// process has it and waits for a message: then it can be read, and nothing else. own is for the
	// one that this process is.
	session   fleet.Session
	kept, own bool
	// home is where its changes go, the folder of the user, as they read it.
	home string
	had  takenOver
}

func (wt workedWorktree) inUse() bool { return wt.busy != "" || wt.locked }

// called is what the user knows wt by: the name of its session, or that of the worktree of a task.
func (wt workedWorktree) called() string {
	if wt.own {
		return "this session"
	}
	return cmp.Or(wt.session.Name, wt.name)
}

// named is called with the name of the worktree behind it, where that is another one.
func (wt workedWorktree) named() string {
	if wt.session.ID == "" {
		return "the copy " + wt.name
	}
	return wt.called() + " (" + wt.name + ")"
}

// hold runs do while no task can work in wt, and while nobody can even read there when lock is
// config.TryLockDir.
func (wt workedWorktree) hold(lock func(dir string) (func(), error), do func() (string, error)) (string, error) {
	if wt.own { // this process has the lock, and does one thing after the other
		return do()
	}
	release, err := lock(wt.dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", ui.TermSafe(wt.name), err)
	}
	defer release()
	return do()
}

// asks reports whether the session that it is of waits for an answer in the middle of a turn.
func (wt workedWorktree) asks() bool {
	return wt.session.InTurn && wt.session.State == fleet.NeedsInput
}

// whenFree says what has to happen before a worktree that is locked can be applied.
func (wt workedWorktree) whenFree() string {
	switch {
	case wt.session.ID == "":
		return ""
	case wt.asks():
		return "kode attach " + wt.session.ID + " opens it, and once it has your answer and is done this can be applied"
	}
	return "it can be applied as soon as its turn is over, and kode stop " + wt.session.ID + " ends it now"
}

// inTheWay says who works in wt, "" for nobody.
func (wt workedWorktree) inTheWay() string {
	name := ui.TermSafe(wt.session.Name)
	switch {
	case wt.busy != "":
		return wt.busy + " is still working in it"
	case !wt.locked:
		return ""
	case name == "":
		return "a task of another kode session is still working in it"
	case wt.asks():
		return "the session " + name + " needs you in the middle of its work"
	}
	return "the session " + name + " is working in it"
}

// detail says what wt holds, or who works in it.
func (wt workedWorktree) detail(now time.Time) string {
	if who := wt.inTheWay(); who != "" {
		return who
	}
	if wt.broken != nil {
		return "cannot be read: " + ui.TermSafe(wt.broken.Error())
	}
	holds := held(wt.open, wt.commits, wt.aside, wt.ignored)
	if !wt.had.at.IsZero() {
		return holds + " · " + wt.had.says(false)
	}
	return holds + " · " + ago(wt.changed, now)
}

const notCommitted = " not committed"

// held is what a worktree holds in words, without what it does not.
func held(open, commits, aside, ignored int) string {
	var parts []string
	for _, p := range []struct {
		n   int
		say string
	}{
		{open, textutil.Plural(open, "file", "files") + notCommitted},
		{commits, textutil.Plural(commits, "commit", "commits") + " of its own"},
		{aside, "on its branch only"},
		{ignored, "ignored by git"},
	} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.say))
		}
	}
	return cmp.Or(strings.Join(parts, " · "), "no changes")
}

// worktreesWithWork lists the task worktrees of this repository.
func (a *app) worktreesWithWork(ctx context.Context) ([]workedWorktree, error) {
	if err := a.checkGitRepository(); err != nil {
		return nil, err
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
	kept = slices.DeleteFunc(kept, func(wt keptWorktree) bool { return wt.halfMade() }) // nobody has worked in those
	var sessions []fleet.Session
	if !a.fleet.Empty() {
		sessions, _ = a.fleet.List(ctx) // they only give the names
	}
	home := a.home()
	out := make([]workedWorktree, len(kept))
	for i, wt := range kept {
		if out[i], err = a.workIn(ctx, wt); err == nil {
			out[i].had = a.takenOf(ctx, wt.taskWorktree, out[i].start)
		}
		out[i].broken = err
		if at := slices.IndexFunc(sessions, func(row fleet.Session) bool { return sessionWorktreeName(row.ID) == wt.name }); at >= 0 {
			out[i].session, out[i].own = sessions[at], sessions[at].ID == a.ownFleetID()
		}
		for _, t := range a.Subagents.BackgroundTasks() {
			if t.Running && filepath.Base(t.Worktree) == wt.name {
				out[i].busy = t.Name
			}
		}
		if team := a.teamIn(wt.name); team != "" {
			out[i].busy = team
		}
		out[i].home = home
		if out[i].own {
			out[i].kept = true
			if tasks, commands := a.besideTurn(); len(tasks)+len(commands) > 0 {
				out[i].busy, _, _ = strings.Cut(append(tasks, commands...)[0], " ")
			}
			continue
		}
		out[i].locked = isLocked(config.TryReadDir, wt.dir)
		out[i].kept = !out[i].locked && out[i].session.ID != "" && isLocked(config.TryLockDir, wt.dir)
	}
	slices.SortStableFunc(out, byNews)
	return out, nil
}

// byNews has the worktree of this session first, then those with something that the user has not
// applied yet, and of each kind the one that changed last.
func byNews(a, b workedWorktree) int {
	rank := func(wt workedWorktree) int {
		switch {
		case wt.own:
			return 0
		case wt.open+wt.commits+wt.aside > 0 && (wt.had.at.IsZero() || len(wt.had.new) > 0):
			return 1
		}
		return 2
	}
	return cmp.Or(rank(a)-rank(b), b.changed.Compare(a.changed))
}

// userFolder is the folder of the user, which the changes of every worktree go to: the one that this
// kode works in, or for a session that works in a worktree of its own the one it was started for.
func (a *app) userFolder() (string, error) {
	if a.background != nil {
		return cmp.Or(a.background.origin, a.Workspace.CWD), nil
	}
	if inOwnWorktree(a.Workspace) {
		return "", errors.New("kode was started in a copy that it made itself, and nothing is applied to one: type /worktrees in your own folder")
	}
	return a.Workspace.CWD, nil
}

// inOwnWorktree reports whether ws is a worktree that kode made, beside the folder of the user.
func inOwnWorktree(ws config.WorkspacePaths) bool {
	kept, err := os.Stat(ws.WorktreesDir)
	if err != nil {
		return false
	}
	_, inside := pathguard.BelowByIdentity(kept, ws.WorktreeRoot)
	return inside
}

// home is that folder as the user reads it.
func (a *app) home() string {
	folder, err := a.userFolder()
	if err != nil || folder == a.Workspace.CWD {
		folder = a.Workspace.WorktreeRoot
	}
	return ui.ShortenPath(termSafe(folder), a.Workspace.UserHomeDir, 0)
}

// atHome returns the kode that has the folder of the user: this one, or one that is opened there.
func (a *app) atHome() (home *app, done func(), err error) {
	folder, err := a.userFolder()
	if err != nil || folder == a.Workspace.CWD {
		return a, func() { /* it goes on */ }, err
	}
	home, err = newApp(cliOptions{HomeDir: a.Workspace.HomeDir, CWD: folder})
	return home, func() { _ = home.Close() }, err
}

func isLocked(lock func(dir string) (func(), error), dir string) bool {
	release, err := lock(dir)
	if err == nil {
		release()
	}
	return errors.Is(err, config.ErrLocked)
}

// teamIn names the team of this session that works in the worktree called name,
// if one does.
func (a *app) teamIn(name string) string {
	if crew := a.swarm().Crew(); crew != nil && !crew.Ended() && strings.HasPrefix(name, "team-"+crew.Run().ID+"-") {
		return "the team of this session (/swarm stop ends it)"
	}
	if run := a.teamwork().at(); run != nil && strings.HasPrefix(name, run.id+"-") {
		return "the teamwork run of this session (/teamwork pause stops it)"
	}
	return ""
}

// startOf is the commit that wt was made at. Its branch was made at the first commit of
// the branch's reflog; without one, its history left that of the checkout
// where the two still agree.
func (a *app) startOf(ctx context.Context, wt taskWorktree) (string, error) {
	made, err := a.runGitIn(ctx, wt, "reflog", "show", "--format=%H", "--no-show-signature", "refs/heads/"+wt.branch)
	if err != nil || made == "" {
		if made, err = a.runGit(ctx, "rev-parse", "HEAD"); err != nil {
			return "", err
		}
	}
	return a.runGitIn(ctx, wt, "merge-base", made[strings.LastIndexByte(made, '\n')+1:], "HEAD")
}

// workIn finds out what wt holds.
func (a *app) workIn(ctx context.Context, wt keptWorktree) (w workedWorktree, err error) {
	w.keptWorktree = wt
	if w.start, err = a.startOf(ctx, wt.taskWorktree); err != nil {
		return w, err
	}
	count, err := a.runGitIn(ctx, wt.taskWorktree, "rev-list", "--count", w.start+"..HEAD")
	if err != nil {
		return w, err
	}
	if w.commits, err = strconv.Atoi(count); err != nil {
		return w, err
	}
	if count, err := a.runGitIn(ctx, wt.taskWorktree, "rev-list", "--count", "HEAD..refs/heads/"+wt.branch); err == nil { // the task may have renamed it
		w.aside, _ = strconv.Atoi(count)
	}
	w.open, w.ignored, err = a.openFilesIn(ctx, wt.taskWorktree)
	return w, err
}

// findWorktree matches name exactly, or as the start of one name only. That of its session, which
// the list begins with, and the ID of that will do as well.
func findWorktree(kept []workedWorktree, name string) (workedWorktree, error) {
	var hits []workedWorktree
	for _, wt := range kept {
		if wt.name == name {
			return wt, nil
		}
		if strings.HasPrefix(wt.name, name) || wt.session.ID != "" && (wt.session.ID == name || strings.EqualFold(wt.session.Name, name)) {
			hits = append(hits, wt)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return workedWorktree{}, fmt.Errorf("%d copies are named %q (/worktrees lists them)", len(hits), ui.TermSafe(name))
}

func (u *changesUI) listWorktrees(kept []workedWorktree) string {
	var b strings.Builder
	b.WriteString("copies of " + u.app.home() + ":")
	for _, wt := range kept {
		item := wt.item(u.now())
		fmt.Fprintf(&b, "\n  %s  %s", ui.TermSafe(item.Label), item.Note)
	}
	b.WriteString("\n/worktrees <name> prints its diff")
	return b.String()
}

// item is the row of wt in the list: first what the user knows it by, and its own name last.
func (wt workedWorktree) item(now time.Time) ui.PickItem {
	row := ui.PickItem{Label: wt.called(), Note: wt.detail(now)}
	if row.Label != wt.name {
		row.Note += " · " + wt.name
	}
	return row
}

func (u *changesUI) pickWorktree(ctx context.Context, kept []workedWorktree) (string, error) {
	items := make([]ui.PickItem, len(kept))
	for i, wt := range kept {
		items[i] = wt.item(u.now())
	}
	idx, ok, err := u.prompter.Pick(ctx, "Copies of "+u.app.home(), items)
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
	apply := func() (string, error) {
		return wt.hold(config.TryReadDir, func() (string, error) { return u.apply(ctx, wt, changes) })
	}
	said := ""
	if wt.ignored > 0 && len(changes.files) == 0 {
		said = "what git ignores is not shown; it is in " + ui.TermSafe(wt.dir)
	}
	if len(changes.files) > 0 {
		var applies bool
		if said, applies, err = u.show(ctx, wt.named(), changes, !wt.inUse()); err != nil || *u.next != "" || !u.prompter.CanAnswer() {
			return said, err
		}
		if applies {
			did, err := apply()
			return strings.TrimPrefix(said+"\n"+did, "\n"), err
		}
	}
	if wt.inUse() {
		return strings.TrimPrefix(said+"\n"+wt.detail(u.now())+"; "+cmp.Or(wt.whenFree(), "it can be applied when the task is done"), "\n"), nil
	}
	type action struct {
		item ui.PickItem
		run  func() (string, error)
	}
	var actions []action
	label := ui.PickItem{Label: "Apply it to " + wt.home, Note: "as uncommitted changes"}
	if len(changes.files) == 0 {
		label = ui.PickItem{Label: "Take back out of " + wt.home + " what was applied", Note: firstNames(wt.had.new)}
		apply = func() (string, error) { return u.applyWorktree(ctx, wt) } // which asks
	}
	if len(changes.files)+len(wt.had.new) > 0 {
		actions = append(actions, action{label, apply})
	}
	if wt.commits > 0 && wt.open == 0 && wt.aside == 0 {
		actions = append(actions, action{
			ui.PickItem{Label: fmt.Sprintf("Apply its %d %s", wt.commits, textutil.Plural(wt.commits, "commit", "commits")), Note: "git cherry-pick on the branch of " + wt.home},
			func() (string, error) {
				return wt.hold(config.TryReadDir, func() (string, error) { return u.cherryPick(ctx, wt) })
			},
		})
	}
	if remove := (ui.PickItem{Label: "Remove the copy", Note: "with its branch"}); !wt.own {
		if wt.kept {
			remove = ui.PickItem{Label: "End the session and remove the copy", Note: "what was said in it stays"}
		}
		actions = append(actions, action{remove, func() (string, error) { return u.removeWorktree(ctx, wt) }})
	}
	actions = append(actions, action{ui.PickItem{Label: "Leave it"}, func() (string, error) { return "", nil }})
	items := make([]ui.PickItem, len(actions))
	for i, a := range actions {
		items[i] = a.item
	}
	idx, ok, err := u.prompter.Pick(ctx, wt.named()+" · "+changes.summary(), items)
	if err != nil || !ok {
		return said, ignoreInterrupt(err)
	}
	did, err := actions[idx].run()
	return strings.TrimPrefix(said+"\n"+did, "\n"), err
}

// show opens changes in the viewer, from which the user can apply those that are not in their folder
// yet; without a terminal it returns them as text. The comments the user leaves go to the agent with
// the next message, or at once when they are sent.
func (u *changesUI) show(ctx context.Context, name string, changes gitChanges, elsewhere bool) (said string, apply bool, err error) {
	if !u.prompter.CanAnswer() {
		return ui.TermSafe(name+" · "+changes.summary()) + "\n\n" + ui.TermSafe(changes.text), false, nil
	}
	src := ui.NewDiffSource(name, changes.summary(), changes.text)
	if src.Applies = elsewhere; elsewhere {
		src.Closing = " for other choices"
	}
	dec, err := u.prompter.ViewArtifact(ctx, src, false)
	if err != nil {
		return "", false, ignoreInterrupt(err)
	}
	comments, err := src.Comments()
	if err != nil {
		return "", false, err
	}
	apply = dec.Action == ui.ArtifactApply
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
		return "", apply, nil
	}
	give := func(ctx context.Context) (string, error) {
		u.tell(ctx, "diff_comments", fmt.Sprintf("The user commented on the diff of %s:%s", name, b.String()))
		if dec.Action == ui.ArtifactSendComments {
			*u.next = "Address my comments on the diff of " + name + "."
			return "", nil
		}
		return waitingComments(n), nil
	}
	if slash.IsBeside(ctx) {
		return u.app.held(give), apply, nil
	}
	said, err = give(ctx)
	return said, apply, err
}

func indentLines(s, indent string) string {
	return indent + strings.ReplaceAll(s, "\n", "\n"+indent)
}

// tell gives the agent text with the next message.
func (u *changesUI) tell(ctx context.Context, tag, text string) {
	u.session.AddUserContext(ui.ContextBlock(tag, text))
	if tag == "worktree_update" && len(u.session.History()) == 1 {
		return // no conversation has begun yet, and kode -c goes on with the one before
	}
	u.active.saveBestEffort(ctx, u.app, u.session)
}

// confirmed asks before doing something with wt, which lock is for.
func (u *changesUI) confirmed(ctx context.Context, question string, wt workedWorktree, lock func(dir string) (func(), error), do func() (string, error)) (string, error) {
	yes, err := u.prompter.Confirm(ctx, question)
	if err != nil || !yes {
		return "cancelled", ignoreInterrupt(err)
	}
	return wt.hold(lock, do)
}

func (u *changesUI) applyWorktree(ctx context.Context, wt workedWorktree) (string, error) {
	if wt.broken != nil {
		return "", wt.broken
	}
	changes, err := u.app.changesSince(ctx, wt.taskWorktree, wt.start)
	if err != nil {
		return "", err
	}
	if len(changes.files)+len(wt.had.new) == 0 {
		return "", fmt.Errorf("%s changes nothing", ui.TermSafe(wt.name))
	}
	if err := changes.checkPatch(); err != nil {
		return "", err
	}
	question := fmt.Sprintf("Apply the changes of %s (%s) to %s, uncommitted?", ui.TermSafe(wt.called()), changes.summary(), wt.home)
	if len(changes.files) == 0 {
		question = fmt.Sprintf("Take back out of %s what was applied from %s (%s)? What you have changed there stays.", wt.home, ui.TermSafe(wt.called()), firstNames(wt.had.new))
	}
	return u.confirmed(ctx, question, wt, config.TryReadDir, func() (string, error) { return u.apply(ctx, wt, changes) })
}

// putAgain asks about what was applied before and is not in the folder any more, and returns what goes in
// then, and the files that are to stay without it. Where it would not fit there is nothing to ask: the
// user has not taken those lines out but gone on with them.
func (u *changesUI) putAgain(ctx context.Context, home *app, wt workedWorktree, changes gitChanges, f fitting) (_ fitting, out []string, err error) {
	tried, err := home.fit(ctx, wt.name, wt.start, changes.patch, f.gone)
	if err != nil {
		return f, nil, err
	}
	in := func(files []string) func(string) bool {
		return func(file string) bool { return slices.Contains(files, file) }
	}
	fits := slices.DeleteFunc(slices.Clone(f.gone), in(tried.open))
	if len(fits) == 0 {
		return f, nil, nil
	}
	yes, err := u.prompter.Confirm(ctx, "Something that was applied before is not in "+firstNames(fits)+" any more. Put it in again? What you have changed there stays.")
	if err != nil {
		return f, nil, err
	}
	if !yes {
		return f, slices.DeleteFunc(fits, in(f.open)), nil // of these it is said already that they do not fit
	}
	f, err = home.fit(ctx, wt.name, wt.start, changes.patch, fits)
	return f, nil, err
}

func (u *changesUI) apply(ctx context.Context, wt workedWorktree, changes gitChanges) (string, error) {
	if err := changes.checkPatch(); err != nil {
		return "", err
	}
	// The session that it is of may have gone on while the user looked.
	if now, err := u.app.changesSince(ctx, wt.taskWorktree, wt.start); err != nil {
		return "", err
	} else if !bytes.Equal(now.patch, changes.patch) {
		return "", errWorkedOn
	}
	home, done, err := u.app.atHome()
	if err != nil {
		return "", err
	}
	defer done()
	f, err := home.fit(ctx, wt.name, wt.start, changes.patch, nil)
	var out []string
	if err == nil && len(f.gone) > 0 {
		if f, out, err = u.putAgain(ctx, home, wt, changes, f); errors.Is(err, ui.ErrInputInterrupted) {
			return "cancelled", nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("nothing was applied: %w", err)
	}
	if len(f.open) == 0 && len(f.files) == 0 {
		return u.hasItAll(home, wt, f), nil
	}
	said := ""
	if len(f.open) > 0 {
		misfits := firstNames(f.open) + " " + textutil.Plural(len(f.open), "does", "do") + " not fit what is in " + wt.home + " by now"
		way := u.bringTogether(ctx, home, wt, changes, f.open)
		if len(f.files) == 0 {
			return "", fmt.Errorf("%s, and nothing was changed there\n%s", misfits, way)
		}
		names := make([]string, len(f.files))
		for i, file := range f.files {
			names[i] = file.path
		}
		yes, err := u.prompter.Confirm(ctx, fmt.Sprintf("%s. Apply the rest (%s)?", misfits, firstNames(names)))
		if err != nil || !yes {
			return "nothing was applied\n" + way, ignoreInterrupt(err)
		}
		said = "\nnot applied: " + firstNames(f.open) + "\n" + way
	}
	if len(out) > 0 {
		said += "\nnot put in again: " + firstNames(out)
	}
	said = wt.leavesOut(changes) + cmp.Or(said, wt.whatNext(len(changes.submodules)+changes.unread > 0))
	if f.merged && len(changes.files) > 0 {
		said = ", merged with what was there" + said
	}
	unlock, err := config.LockFile(filepath.Dir(home.appliedPath(wt.name))) // nobody else applies anything now
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := home.applyPatch(ctx, f.patch); err != nil {
		return "", err
	}
	if wt.own {
		u.app.background.appliesHere()
	}
	home.keepApplied(wt.name, f.note, f.there)
	u.tell(ctx, "worktree_update", fmt.Sprintf("The user applied the changes of task worktree %s to %s, uncommitted. Not applied: %s.", wt.name, wt.home, cmp.Or(strings.Join(f.open, ", "), "none")))
	if len(changes.files) == 0 {
		return fmt.Sprintf("✓ took back out of %s what was applied: %s%s", wt.home, f.summary(), said), nil
	}
	return fmt.Sprintf("✓ applied %s to %s%s", f.summary(), wt.home, said), nil
}

// hasItAll says that nothing of f was to apply. What was applied before keeps its time.
func (u *changesUI) hasItAll(home *app, wt workedWorktree, f fitting) string {
	if had, err := os.ReadFile(home.appliedPath(wt.name)); err != nil || !bytes.Equal(had, f.note) {
		home.keepApplied(wt.name, f.note, f.there)
	}
	if wt.own {
		u.app.background.appliesHere()
	}
	if n := len(f.gone); n > 0 {
		return fmt.Sprintf("nothing was changed: %s %s", firstNames(f.gone), textutil.Plural(n, "stays as you have made it", "stay as you have made them"))
	}
	return wt.home + " has all of its changes already, so they count as applied"
}

// leavesOut says what of wt never comes with changes.
func (wt workedWorktree) leavesOut(changes gitChanges) (out string) {
	dir := ui.TermSafe(wt.dir)
	if wt.ignored > 0 {
		out = fmt.Sprintf("\nnot applied: %d %s that git ignores, in %s", wt.ignored, textutil.Plural(wt.ignored, "path", "paths"), dir)
	}
	if n := changes.unread; n > 0 {
		out += fmt.Sprintf("\nnot applied: %d %s that cannot be read, in %s", n, textutil.Plural(n, "file", "files"), dir)
	}
	if n := len(changes.submodules); n > 0 {
		out += fmt.Sprintf("\nnot applied: the files in %s, %s, which kode does not look into; they are in %s", firstNames(changes.submodules), textutil.Plural(n, "a submodule", "submodules"), dir)
	}
	return out
}

// mostMisfit is how much of the changes that do not fit the model gets to read.
const mostMisfit = 32 << 10

// bringTogether says how the files that the user and somebody in wt have changed in the same places
// come together, so that they fit. The session in wt can read the folder of home, which is that of
// the user. Nobody is left in the worktree of a task, and kode may not read it: it gets the changes.
func (u *changesUI) bringTogether(ctx context.Context, home *app, wt workedWorktree, changes gitChanges, files []string) string {
	it := textutil.Plural(len(files), "it", "them")
	folder := ui.ShortenPath(termSafe(home.Workspace.WorktreeRoot), home.Workspace.UserHomeDir, 0)
	who := "its session (kode attach " + wt.session.ID + ")"
	switch {
	case wt.own:
		who = "this session"
	case wt.session.ID == "" && home != u.app:
		return fmt.Sprintf("to get %s, type /worktrees in %s: kode can work %s in by hand there", it, folder, it)
	case wt.session.ID == "":
		var left strings.Builder
		each := patchOfEach(changes.patch)
		for _, file := range files {
			left.WriteString(each[file])
		}
		u.tell(ctx, "worktree_update", fmt.Sprintf("These changes of task worktree %s do not fit the files here, which have others in the same places. Should the user want them, work them in by hand and keep what is here.\n%s", wt.name, textutil.Cut(left.String(), mostMisfit, "\n(cut here)")))
		return fmt.Sprintf("to get %s, tell kode: \"work the rest of %s into our files\"", it, ui.TermSafe(wt.name))
	}
	return fmt.Sprintf("to get %s, tell %s: \"bring your %s up to date with %s, and keep your changes\", then /worktrees again", it, who, firstNames(files), folder)
}

// errWorkedOn keeps what nobody has looked at out of the checkout.
var errWorkedOn = errors.New("it has changed since you looked at it, and nothing was applied; /worktrees shows it as it is now")

// whatNext says what the user can do with wt once they have its changes, or all but what only it has.
func (wt workedWorktree) whatNext(holdsMore bool) string {
	switch {
	case wt.own:
		return "\nthis session can go on, and /worktrees applies what it changes later as well"
	case holdsMore:
		return ""
	case wt.kept:
		return "\nthe session stays, and /worktrees applies what it changes later as well" +
			"\ndone with it? /worktrees remove " + ui.TermSafe(wt.name) + " ends it and removes the copy"
	}
	return " · /worktrees remove " + ui.TermSafe(wt.name) + " when you are done with it"
}

func (u *changesUI) takeCommits(ctx context.Context, wt workedWorktree) (string, error) {
	if wt.broken != nil {
		return "", wt.broken
	}
	if wt.aside > 0 {
		return "", fmt.Errorf("the files of %s are not at the last commit of its branch; put them there with git -C '%s' switch %s", ui.TermSafe(wt.name), ui.TermSafe(wt.dir), ui.TermSafe(wt.branch))
	}
	if wt.commits == 0 {
		return "", fmt.Errorf("%s has no commits of its own; apply takes its changes", ui.TermSafe(wt.name))
	}
	if wt.open > 0 {
		return "", fmt.Errorf("%s has uncommitted changes, which commits would leave behind; apply takes everything", ui.TermSafe(wt.name))
	}
	question := fmt.Sprintf("Apply the %d %s of %s to the branch of %s?", wt.commits, textutil.Plural(wt.commits, "commit", "commits"), ui.TermSafe(wt.called()), wt.home)
	return u.confirmed(ctx, question, wt, config.TryReadDir, func() (string, error) { return u.cherryPick(ctx, wt) })
}

func (u *changesUI) cherryPick(ctx context.Context, wt workedWorktree) (string, error) {
	if now, err := u.app.workIn(ctx, wt.keptWorktree); err != nil {
		return "", err
	} else if now.commits != wt.commits || now.open+now.aside > 0 {
		return "", errWorkedOn
	}
	changes, err := u.app.changesSince(ctx, wt.taskWorktree, wt.start)
	if err != nil {
		return "", err
	}
	head, err := u.app.runGitIn(ctx, wt.taskWorktree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	home, done, err := u.app.atHome()
	if err != nil {
		return "", err
	}
	defer done()
	commits, n, err := home.notTaken(ctx, wt.start, head)
	if err != nil {
		return "", err
	}
	if err := home.pickCommits(ctx, commits); err != nil {
		return "", err
	}
	home.keepApplied(wt.name, changes.patch, nil)
	u.tell(ctx, "worktree_update", fmt.Sprintf("The user put the commits of task worktree %s on the branch of %s.", wt.name, wt.home))
	return fmt.Sprintf("✓ applied %d %s to the branch of %s%s", n, textutil.Plural(n, "commit", "commits"), wt.home, wt.whatNext(false)), nil
}

func (u *changesUI) removeWorktree(ctx context.Context, wt workedWorktree) (string, error) {
	switch {
	case wt.own:
		return "", errors.New("this session works in it: in your own folder the same command ends the session and removes the copy")
	case wt.kept:
		return u.endSession(ctx, wt)
	}
	question := fmt.Sprintf("Remove %s for good, with its branch (%s)?", ui.TermSafe(wt.named()), wt.detail(u.now()))
	return u.confirmed(ctx, question, wt, config.TryLockDir, func() (string, error) {
		return "removed " + ui.TermSafe(wt.name), u.discard(ctx, wt)
	})
}

func (u *changesUI) discard(ctx context.Context, wt workedWorktree) error {
	if err := u.app.removeWorktree(ctx, wt.dir, wt.branch); err != nil {
		return err
	}
	u.app.purgeWorktreeIndexIfInitialized(ctx, wt.dir)
	return nil
}

// holdsNow stands for all that would go with wt.
func (u *changesUI) holdsNow(ctx context.Context, wt workedWorktree) (string, error) {
	now, err := u.app.workIn(ctx, wt.keptWorktree)
	if err != nil {
		return "", err
	}
	changes, err := u.app.changesSince(ctx, wt.taskWorktree, now.start)
	return held(now.open, now.commits, now.aside, now.ignored) + "\n" + string(changes.patch), err
}

// endSession ends the session that rests in wt and removes both, after a yes: the process, the
// worktree with its branch, and the row in the list of sessions. The conversation stays, and is one
// of the folder that the session was started for.
func (u *changesUI) endSession(ctx context.Context, wt workedWorktree) (string, error) {
	was, err := u.holdsNow(ctx, wt)
	if err != nil {
		return "", err
	}
	name := ui.TermSafe(wt.session.Name)
	yes, err := u.prompter.Confirm(ctx, fmt.Sprintf("End the session %s, and remove its copy for good, with its branch (%s)? What was said in it stays.", name, wt.detail(u.now())))
	if err != nil || !yes {
		return "cancelled", ignoreInterrupt(err)
	}
	s := newSupervisor(u.app.Workspace.HomeDir)
	defer s.Close()
	row, err := s.store.Find(ctx, wt.session.ID)
	if err != nil {
		return "", err
	}
	if row.InTurn || row.State == fleet.Working { // a message came while the question stood there
		return "", fmt.Errorf("nothing was removed: the session %s is working again", name)
	}
	if _, err := s.stop(ctx, row); err != nil {
		return "", err
	}
	if _, err := wt.hold(config.TryLockDir, func() (string, error) {
		now, err := u.holdsNow(ctx, wt)
		if err == nil && now != was {
			err = errors.New("it has changed since you were asked; /worktrees shows it as it is now")
		}
		if err != nil {
			return "", err
		}
		return "", u.discard(ctx, wt)
	}); err != nil {
		return "", fmt.Errorf("the session %s has ended, and its copy stays: %w", name, err)
	}
	if _, err := s.remove(ctx, row); err != nil {
		return "", fmt.Errorf("the session %s has ended and its copy is gone, and it is still on the list of kode agents: %w", name, err)
	}
	id := memory.ShortSessionID(row.SessionID)
	opens := "/resume " + id
	if row.Origin != u.app.Workspace.CWD {
		opens = resumeCommand(row.Origin, id)
	}
	return fmt.Sprintf("✓ ended the session %s and removed its copy · %s opens its conversation", name, opens), nil
}
