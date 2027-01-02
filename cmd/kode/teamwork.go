package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const teamworkUsage = "usage: /teamwork <goal>, or /teamwork and one of these: board · status · pause · resume · raise usd=<amount> tokens=<n> minutes=<n> rounds=<n> · accept <reason> · revise <what> · cancel [reason]; the id of a run after the verb means that one and not the newest"

// howItAsks tells how to be asked less.
const howItAsks = "Its agents ask you what the mode that you choose now makes them ask, whatever mode the session is in later; in auto mode that is only what the OS sandbox does not contain"

// teamworkUI is /teamwork: a long project that kode runs by itself, once the
// user has approved its specification. It belongs to the repository and not to
// the conversation, and goes on beside it.
type teamworkUI struct {
	ctx    context.Context // of the session
	app    *app
	engine *teamwork.Engine
	asks   func(agentName string) bool                        // whether it waits for a permission
	repo   func(ctx context.Context) (note string, err error) // sees to a repository with a commit

	mu sync.Mutex
	// scoping is set while the plan that is submitted next is a specification,
	// and revising names the run that it is a new version for.
	scoping  bool
	revising string
	// history is the conversation until a run has been approved in it: a session that
	// was closed after /teamwork and resumed has it from there.
	history func() []llm.Message
	run     *teamworkRun // nil while none works in this process
	blocked string       // why the last run of this process waits for the user
	began   atomic.Bool  // one has begun or gone on in this process
}

// teamworkRun is a run at work.
type teamworkRun struct {
	id     string
	crew   *teamworkCrew
	tree   *teamTree
	cancel context.CancelFunc
	mode   *agent.OwnMode
	passed string   // how many of its milestones have
	lines  []string // of the engine, not shown yet

	changed     chan struct{} // see draw
	over, drawn chan struct{}
	left        atomic.Bool // this process has let go of it
	done        chan struct{}
}

func newTeamworkUI(ctx context.Context, a *app, asks func(agentName string) bool) *teamworkUI {
	t := &teamworkUI{ctx: ctx, app: a, asks: asks, repo: a.gitForTeam}
	t.engine = teamwork.New(teamwork.Options{
		DB: a.StateDB.DB, Dir: filepath.Join(a.Workspace.ProjectStateDir, "teamwork"),
		Open: t.open, Notify: t.progress, Scrub: scrubSecretsOnly, Waiting: t.waits, Decided: a.rememberDecisions, Alone: a.Authorizer.Unattended,
	})
	return t
}

// teamwork is nil with -p, and until the session is open. Its methods that
// others call take that for a session without a run.
func (a *app) teamwork() *teamworkUI { return a.teamworkRef.Load() }

// treeFile holds what is known of the worktrees of a run.
func (t *teamworkUI) treeFile(id string) string {
	return filepath.Join(t.app.Workspace.ProjectStateDir, teamsDir, id, "worktrees.json")
}

// open gives the engine the agents and the worktrees of a run.
func (t *teamworkUI) open(ctx context.Context, id string) (teamwork.Crew, teamwork.Workspace, error) {
	file := t.treeFile(id)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, nil, err
	}
	t.mu.Lock()
	before := t.run.tree
	t.mu.Unlock()
	if before != nil { // the run is taken up again, such as after a full disk, and this kode holds them still
		before.Suspend()
	}
	tree, err := t.app.openTeamTree(ctx, id, file)
	if err != nil {
		return nil, nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.run.tree, t.run.crew = tree, newTeamworkCrew(t.app, tree, t.run.mode, t.show)
	return t.run.crew, &teamworkFiles{app: t.app, tree: tree, crew: t.run.crew}, nil
}

// progress shows a line of the engine and the state of the milestones.
func (t *teamworkUI) progress(line string) {
	if !strings.HasPrefix(line, "Teamwork") {
		line = "teamwork: " + line
	}
	t.mu.Lock()
	if t.run != nil {
		t.run.lines = append(t.run.lines, line)
	}
	t.mu.Unlock()
	t.show()
}

// say shows the lines that the engine has said meanwhile.
func (t *teamworkUI) say(run *teamworkRun) {
	t.mu.Lock()
	lines := run.lines
	run.lines = nil
	t.mu.Unlock()
	for _, line := range lines {
		t.app.activity.Info(oneLineMax(line, maxWarningRunes))
	}
}

// show has the milestones drawn anew.
func (t *teamworkUI) show() {
	if run := t.at(); run != nil {
		signalOn(run.changed)()
	}
}

// draw shows what the engine says, the milestones of a run and the footer. It is
// a goroutine of its own: a dialog may hold the output for hours, and the run
// goes on meanwhile.
func (t *teamworkUI) draw(run *teamworkRun) {
	defer crash.Recover()
	defer close(run.drawn)
	for {
		select {
		case <-run.over:
			return
		case <-run.changed:
		}
		t.say(run)
		st, err := t.engine.Status(t.ctx, run.id)
		if err != nil {
			continue
		}
		items := milestoneItems(st)
		if len(items) > 0 {
			passed := len(slices.DeleteFunc(slices.Clone(items), func(it ui.TodoItem) bool { return it.Status != ui.TodoCompleted }))
			t.mu.Lock()
			run.passed = fmt.Sprintf(" %d/%d", passed, len(items))
			t.mu.Unlock()
		}
		t.drawn(items, true)
	}
}

// drawn pins items above the prompt while the run works.
func (t *teamworkUI) drawn(items []ui.TodoItem, working bool) {
	t.app.activity.SetBoard(items, working)
	if working {
		t.app.background.teamsChanged("")
	}
	if t.app.footerChanged != nil {
		t.app.footerChanged()
	}
}

// planned leaves out the milestones that a later plan has replaced before
// anything was done for them.
func planned(milestones []teamwork.MilestoneStatus) []teamwork.MilestoneStatus {
	return slices.DeleteFunc(slices.Clone(milestones), func(m teamwork.MilestoneStatus) bool {
		return m.State == teamwork.MilestoneCancelled && len(m.Tasks) == 0
	})
}

func milestoneItems(st teamwork.Status) []ui.TodoItem {
	items := make([]ui.TodoItem, 0, len(st.Milestones))
	for _, m := range planned(st.Milestones) {
		it := ui.TodoItem{ID: m.ID, Content: fmt.Sprintf("%s. %s (%s)", m.ID, m.Goal, strings.ReplaceAll(string(m.State), "_", " ")), Status: ui.TodoInProgress}
		switch m.State {
		case teamwork.MilestonePassed:
			it.Status = ui.TodoCompleted
		case teamwork.MilestonePending, teamwork.MilestoneReady, teamwork.MilestoneCancelled:
			it.Status = ui.TodoPending
		}
		items = append(items, it)
	}
	return items
}

func (t *teamworkUI) at() *teamworkRun {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.run
}

// tell gives an agent of the run at work what the user says to it.
func (t *teamworkUI) tell(name, text string) bool {
	crew := t.crew()
	return crew != nil && crew.tell(name, text)
}

// stop ends an agent of the run at work.
func (t *teamworkUI) stop(name string) bool {
	crew := t.crew()
	return crew != nil && crew.stop(name)
}

// crew is nil while no agent can be at work.
func (t *teamworkUI) crew() *teamworkCrew {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.run == nil {
		return nil
	}
	return t.run.crew
}

// blockedBy is why a run waits for the user, or "".
func (t *teamworkUI) blockedBy() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.blocked
}

// waits reports that all agents at work wait for an answer of the user.
func (t *teamworkUI) waits() bool {
	crew := t.crew()
	if crew == nil {
		return false
	}
	working := crew.working()
	return len(working) > 0 && !slices.ContainsFunc(working, func(name string) bool { return !t.asks(name) })
}

// footer names the run that works, or returns "".
func (t *teamworkUI) footer() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.run == nil {
		return ""
	}
	return "teamwork" + t.run.passed
}

// drive has the engine work on a run beside the session.
func (t *teamworkUI) drive(id string, mode agent.Mode) error {
	ctx, cancel := context.WithCancel(t.ctx)
	run := &teamworkRun{id: id, cancel: cancel, mode: agent.NewOwnMode(mode), changed: make(chan struct{}, 1), over: make(chan struct{}), drawn: make(chan struct{}), done: make(chan struct{})}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.run != nil {
		cancel()
		return fmt.Errorf("%s is at work already", t.run.id)
	}
	t.run, t.blocked = run, ""
	t.began.Store(true)
	go t.draw(run)
	go func() {
		defer crash.Recover()
		defer close(run.done)
		defer cancel()
		st, err := t.engine.Run(ctx, id)
		t.ended(run, st, err)
	}()
	return nil
}

// ended puts away what the run used and tells the user how it stands.
func (t *teamworkUI) ended(run *teamworkRun, st teamwork.Status, err error) {
	close(run.over)
	<-run.drawn
	t.say(run)
	if run.tree != nil { // set by this goroutine
		t.putAway(run.tree, err == nil && over(st.State))
	}
	t.mu.Lock()
	t.run = nil // not before the worktrees are free for the next one
	if st.State == teamwork.RunBlocked {
		t.blocked = st.Reason
	}
	t.mu.Unlock()
	defer t.app.background.teamsChanged(fmt.Sprintf("teamwork %s is %s", run.id, cmp.Or(string(st.State), "stopped")))
	if t.app.teamworkOver != nil {
		defer t.app.teamworkOver()
	}
	switch {
	case t.ctx.Err() != nil || run.left.Load() && !over(st.State): // kode ends, or another process goes on with it
		return
	case err != nil:
		t.app.tells(oneLineMax("teamwork: "+run.id+" stopped: "+err.Error(), maxWarningRunes), fleet.NoteNo)
	case over(st.State):
		t.report(st)
	}
	if t.app.Tools != nil && st.State != teamwork.RunCancelled {
		t.app.Tools.NotifyApprovalNeeded(t.ctx, fmt.Sprintf("teamwork %s is %s", run.id, cmp.Or(string(st.State), "stopped")))
	}
	t.drawn(nil, false)
}

// putAway closes the worktrees of a run. When it is over, only those that hold
// something stay.
func (t *teamworkUI) putAway(tree *teamTree, over bool) {
	defer tree.Suspend()
	if !over {
		return
	}
	ctx := context.WithoutCancel(t.ctx)
	err := errors.Join(tree.Discard(ctx, checksPlace), tree.DropAll(ctx))
	if _, cErr := tree.Close(ctx); err != nil || cErr != nil {
		err = errors.Join(err, cErr)
		t.app.activity.Info(oneLineMax("teamwork: not all worktrees were removed: "+err.Error(), maxWarningRunes))
	}
}

// report puts the final report among the artifacts, where the user reads it.
func (t *teamworkUI) report(st teamwork.Status) {
	where := filepath.Join(st.Documents, "final-report.md")
	if raw, err := os.ReadFile(where); err == nil {
		if m, err := t.app.Artifacts.Write(artifact.KindDoc, "teamwork report "+st.ID, string(raw)); err == nil {
			where = "/artifacts " + m.Name
		}
	}
	t.app.activity.Info("teamwork: the report is " + ui.TermSafe(where))
	t.app.background.says("teamwork "+string(st.State)+": the report is on the computer, "+ui.TermSafe(where), wentWell(st.State == teamwork.RunCompleted))
}

// leave stops the run with kode. What it has done is saved.
func (t *teamworkUI) leave() { _ = t.letGo() /* kode ends, whatever still stops */ }

// letGo is leave, with an error when the run has not stopped in time.
func (t *teamworkUI) letGo() error {
	run := t.at()
	if run == nil {
		return nil
	}
	run.left.Store(true)
	run.cancel()
	select {
	case <-run.done:
		return nil
	case <-time.After(taskStopTimeout):
		return errors.New(run.id + " is still stopping")
	}
}

// mention tells the user about a run that waits to go on. It must not hold up
// the prompt.
func (t *teamworkUI) mention() {
	go func() {
		defer crash.Recover()
		t.mentionLatest()
	}()
}

func (t *teamworkUI) mentionLatest() {
	if _, err := os.Stat(filepath.Join(t.app.Workspace.ProjectStateDir, "teamwork")); err != nil {
		return // never used here; the database stays closed
	}
	if st, err := t.latest(t.ctx); err == nil && !over(st.State) && !t.elsewhere(st) {
		t.app.notice(st.ID + " is not finished: /teamwork status, /teamwork resume")
	}
}

// elsewhere reports whether another kode works on the run.
func (t *teamworkUI) elsewhere(st teamwork.Status) bool {
	if run := t.at(); run != nil && run.id == st.ID {
		return false
	}
	release, err := config.TryLockDir(filepath.Join(st.Documents, ".lock"))
	if err == nil {
		release()
	}
	return errors.Is(err, config.ErrLocked)
}

func over(s teamwork.RunState) bool {
	return s == teamwork.RunCompleted || s == teamwork.RunCancelled
}

// errNoTeamwork is the answer to a command about a run where there was none yet.
var errNoTeamwork = errors.New("no teamwork run in this repository\n" + teamworkUsage)

// latest is the run that commands without an id mean.
func (t *teamworkUI) latest(ctx context.Context) (teamwork.Status, error) {
	ids, err := t.engine.Runs(ctx)
	if err != nil {
		return teamwork.Status{}, err
	}
	if run := t.at(); run != nil {
		return t.engine.Status(ctx, run.id)
	}
	if len(ids) == 0 {
		return teamwork.Status{}, errNoTeamwork
	}
	return t.engine.Status(ctx, ids[0])
}

// meant is the run that a command is about: the one that its first word names, or
// the latest.
func (t *teamworkUI) meant(ctx context.Context, words string) (st teamwork.Status, rest string, err error) {
	if id, rest, _ := strings.Cut(words, " "); strings.HasPrefix(id, "tw-") {
		st, err = t.engine.Status(ctx, id)
		return st, strings.TrimSpace(rest), err
	}
	st, err = t.latest(ctx)
	return st, words, err
}

// unfinished are the runs that wait to go on, but for the one called but.
func (t *teamworkUI) unfinished(ctx context.Context, but string) (ids []string, err error) {
	all, err := t.engine.Runs(ctx)
	for _, id := range all {
		if st, err := t.engine.Status(ctx, id); err == nil && id != but && !over(st.State) && st.State != teamwork.RunDraft {
			ids = append(ids, id)
		}
	}
	return ids, err
}

func (t *teamworkUI) status(ctx context.Context, st teamwork.Status, _ string) (string, error) {
	text := t.statusText(st)
	others, err := t.unfinished(ctx, st.ID)
	if len(others) > 0 {
		text += "\nalso not finished: " + strings.Join(others, ", ") + " (/teamwork status <id>)"
	}
	return text, err
}

// command is /teamwork.
func (t *teamworkUI) command(ctx context.Context, args string) (slash.Result, error) {
	verb, rest, _ := strings.Cut(args, " ")
	rest = strings.TrimSpace(rest)
	act := map[string]func(context.Context, teamwork.Status, string) (string, error){
		"pause": t.pause, "resume": t.resume, "raise": t.raise, "accept": t.accept, "cancel": t.cancel,
		"status": t.status, "": t.status,
	}[verb]
	// "/teamwork pause the billing job" is a goal; of the verbs only some take
	// more words than the id of a run.
	bare := rest == "" || strings.HasPrefix(rest, "tw-") && !strings.Contains(rest, " ")
	if verb == "board" && rest == "" {
		return t.app.showBoard(ctx, teamworkBoardKind, func() (string, error) {
			st, err := t.latest(ctx)
			if err != nil {
				return "", err
			}
			return t.statusText(st), nil
		})
	}
	if act == nil && verb != "revise" || !bare && slices.Contains([]string{"pause", "resume", "status"}, verb) {
		return t.start(ctx, args)
	}
	st, rest, err := t.meant(ctx, rest)
	if verb == "" && errors.Is(err, errNoTeamwork) { // who only looks has done nothing wrong
		return slash.Result{Output: err.Error()}, nil
	}
	if err != nil {
		return slash.Result{}, err
	}
	if verb == "revise" {
		return t.revise(st, rest)
	}
	out, err := act(ctx, st, rest)
	return slash.Result{Output: out}, err
}

func (t *teamworkUI) pause(ctx context.Context, st teamwork.Status, _ string) (string, error) {
	err := t.engine.Pause(ctx, st.ID)
	if run := t.at(); err != nil && run != nil && run.id == st.ID {
		run.cancel() // it has not begun yet
		err = nil
	}
	return st.ID + " stops now; what its agents have not handed in is done again after /teamwork resume", err
}

func (t *teamworkUI) resume(_ context.Context, st teamwork.Status, _ string) (string, error) {
	if err := t.ready(); err != nil {
		return "", err
	}
	if over(st.State) {
		return "", fmt.Errorf("%s is %s", st.ID, st.State)
	}
	mode, err := t.mode(st)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s goes on in %s mode", st.ID, mode), t.drive(st.ID, mode)
}

// mode is the one that a run goes on in: that of the session now.
func (t *teamworkUI) mode(st teamwork.Status) (agent.Mode, error) {
	switch mode := t.app.Authorizer.Mode(); {
	case t.elsewhere(st):
		return "", fmt.Errorf("another kode works on %s", st.ID)
	case mode == agent.ModePlan:
		return "", errors.New("its agents work in the mode that the session is in now, and in plan mode they could do nothing: shift+tab, then again")
	default:
		return mode, nil
	}
}

func (t *teamworkUI) accept(ctx context.Context, st teamwork.Status, reason string) (string, error) {
	if reason == "" {
		return "", errors.New("say why the fault may stay: /teamwork accept <reason>")
	}
	mode, err := t.mode(st)
	if err != nil {
		return "", err
	}
	if err := t.engine.Accept(ctx, st.ID, reason); err != nil {
		return "", err
	}
	return fmt.Sprintf("accepted; %s goes on in %s mode", st.ID, mode), t.drive(st.ID, mode)
}

func (t *teamworkUI) cancel(ctx context.Context, st teamwork.Status, reason string) (string, error) {
	if over(st.State) {
		return "", fmt.Errorf("%s is %s", st.ID, st.State)
	}
	if err := t.engine.Cancel(ctx, st.ID, reason); err != nil {
		return "", err
	}
	if _, err := os.Stat(t.treeFile(st.ID)); err == nil && t.at() == nil {
		tree, err := t.app.openTeamTree(ctx, st.ID, t.treeFile(st.ID))
		if err != nil {
			return "", err
		}
		t.putAway(tree, true)
	}
	return st.ID + " is cancelled. What its agents handed in stays: " + cmp.Or(st.Location, "nothing yet"), nil
}

func (t *teamworkUI) raise(ctx context.Context, st teamwork.Status, args string) (string, error) {
	var to teamwork.Limits
	for word := range strings.FieldsSeq(args) {
		name, value, _ := strings.Cut(word, "=")
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || !(n > 0) || n > 1e12 {
			return "", fmt.Errorf("%s: want a number above 0 · %s", ui.TermSafe(word), teamworkUsage)
		}
		switch name {
		case "usd":
			to.USD = n
		case "tokens":
			to.Tokens = int64(n)
		case "minutes":
			to.Minutes = int(n)
		case "rounds":
			to.RepairRounds = int(n)
		case "messages":
			to.Messages = int(n)
		default:
			return "", errors.New(teamworkUsage)
		}
	}
	if err := t.engine.Raise(ctx, st.ID, to); err != nil {
		return "", err
	}
	if st.State == teamwork.RunRunning {
		return "raised; " + st.ID + " goes on", nil
	}
	return "raised; /teamwork resume goes on with " + st.ID, nil
}

// ready says why no run can work here.
func (t *teamworkUI) ready() error {
	crew := t.app.swarm().Crew()
	switch {
	case crew != nil && !crew.Ended():
		return errors.New("this session has a team: /swarm stop, or use another session")
	case !t.app.SandboxStatus.Available:
		return errors.New("teamwork runs commands unasked, which needs the OS sandbox; /doctor says what is missing")
	case !t.app.toolSelection.Offers("plan_submit"):
		return errors.New("teamwork needs the artifacts tools (tools.packs in ~/.kode/config.yaml)")
	}
	return nil
}

// start begins with the specification, which the model settles with the user in
// the conversation.
func (t *teamworkUI) start(ctx context.Context, goal string) (slash.Result, error) {
	if err := t.ready(); err != nil {
		return slash.Result{}, err
	}
	if run := t.at(); run != nil {
		return slash.Result{}, fmt.Errorf("%s is at work · /teamwork status · /teamwork pause", run.id)
	}
	said := "first the specification; nothing runs before you approve it"
	git, err := t.repo(ctx)
	if err != nil {
		return slash.Result{}, fmt.Errorf("teamwork needs a git repository: %w", err)
	}
	if git != "" {
		said = git + "\n" + said
	}
	if waiting, err := t.unfinished(ctx, ""); err == nil && len(waiting) > 0 {
		said += fmt.Sprintf("; %s is not finished and stays as it is (/teamwork resume %s)", waiting[0], waiting[0])
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.scoping, t.revising = true, ""
	return slash.Result{Output: said, AgentPrompt: scopingPrompt(goal)}, nil
}

// revise begins a new version of the specification of a run.
func (t *teamworkUI) revise(st teamwork.Status, what string) (slash.Result, error) {
	switch {
	case t.at() != nil:
		return slash.Result{}, errors.New("pause it first: /teamwork pause")
	case over(st.State):
		return slash.Result{}, fmt.Errorf("%s is %s", st.ID, st.State)
	case what == "":
		return slash.Result{}, errors.New("say what to change: /teamwork revise <what>")
	}
	text, err := os.ReadFile(filepath.Join(st.Documents, "request.md"))
	if err != nil {
		return slash.Result{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.scoping, t.revising = true, st.ID
	return slash.Result{AgentPrompt: fmt.Sprintf(ui.ReviseOpening+`%s: %s

Ask me (ask_user) only what you need for that. Write the whole changed document with artifact_write (kind plan, name "teamwork %s") and submit it with plan_submit. Do not do any of the work yourself. %s The document as it is:

%s`, st.ID, what, st.ID, ui.MyLanguage, text)}, nil
}

func scopingPrompt(goal string) string {
	return ui.TeamworkOpening + ` once I have approved a specification, kode works on it by itself, with several agents, milestones and independent reviews. Your part is the specification and nothing else; do not start the work.

<goal>
` + goal + `
</goal>

` + ui.MyLanguage + `

1. Look at the repository as far as you need to ask good questions and to name the right commands.
2. A run takes four to six times as long as this session would, and its independent reviews are what that buys. This session makes a small app, or gives one a new look, in about half an hour. If the goal is no larger, say so first and offer with ask_user to do it here, or with /swarm. Go on only if I want the run anyway.
3. Ask me with ask_user what you cannot find out and what changes the result: what it has to do, what is out of scope, how each requirement is checked, what nobody may touch, whether network access and new dependencies are allowed, how much it may cost, and when it should stop and ask. One round of at most four questions, with a proposal for each answer, and a second one only when an answer opens something new. Decide the rest yourself, and list it in the body of the specification as what you assumed, so that I can change it.
4. What memory says about this belongs into the specification: the agents of the run do not search it. Write the specification with artifact_write, kind plan, name "teamwork <two or three words>", exactly in the form below. Prefer a command that exits with 0 over a check in words, and run it once if you can, so that you know that it works here.
   When people will see the result, sketch each screen in the body as plain text with real content: what stands first, how one entry looks, where the main action is. One requirement is that the screens look like the sketches, with a check in words by screenshots. A good screen:
` + teamwork.Look + `
5. Submit it with plan_submit. When I ask for changes, change it and submit it again.

` + teamwork.SpecTemplate(goal)
}

// screenNote is told once to an agent that makes something people see. Without it
// one gave a small app a purple gradient, emojis and a card around everything.
const screenNote = "[This is kode, about what people will see, said once. It holds unless the user or the project wants it another way.\n" + teamwork.Look + `
Take screenshots in a wide and in a narrow window, in light and in dark, compare them with this and change what does not hold.]`

// notInWorktrees finds the requirements whose command starts a program of this
// checkout that git ignores, such as .venv/bin/python: the commands run in
// worktrees, which do not have it, so each of them would fail at the end.
func (t *teamworkUI) notInWorktrees(spec teamwork.Spec) error {
	var out teamwork.Problems
	for _, r := range spec.Requirements {
		words := strings.Fields(r.Command)
		i := slices.IndexFunc(words, func(w string) bool { return !strings.Contains(w, "=") })
		if i < 0 || !strings.Contains(words[i], "/") || !filepath.IsLocal(words[i]) {
			continue
		}
		if _, err := t.app.runGit(t.ctx, "check-ignore", "-q", "--", words[i]); err == nil {
			out = append(out, fmt.Sprintf("the command of %s starts %s, which git ignores, so the worktrees in which the commands run do not have it. Write its full path: %s",
				r.ID, words[i], filepath.Join(t.app.Workspace.WorktreeRoot, words[i])))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// runStarted stands in the answer to a specification that was approved. Saved
// sessions hold it.
const runStarted = "has started and does the work by itself"

// asked reports whether the user wants the plan that is submitted next to be a
// specification, and for which run it is a new version.
func (t *teamworkUI) asked() (scoping bool, revising string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.scoping || t.history == nil {
		return t.scoping, t.revising
	}
	history := t.history()
	for _, m := range slices.Backward(history) {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, runStarted) {
			return false, ""
		}
		if m.Role == llm.RoleUser {
			if scoping, revising = askedIn(m.Content); scoping {
				return true, revising
			}
		}
	}
	// In a conversation that was compacted it stands below the summary; a turn that
	// was answered there has had its run.
	for _, text := range slices.Backward(agent.OpenWords(history)) {
		if scoping, revising = askedIn(text); scoping {
			return true, revising
		}
	}
	return false, ""
}

// askedIn reads a message that /teamwork or /teamwork revise has sent.
func askedIn(message string) (scoping bool, revising string) {
	if rest, ok := strings.CutPrefix(message, ui.ReviseOpening); ok {
		id, _, _ := strings.Cut(rest, ":")
		return true, id
	}
	return strings.HasPrefix(message, ui.TeamworkOpening), ""
}

// reviewSpec takes a submitted plan that is a specification, once /teamwork has
// asked for one. ok is false for any other plan, such as that of a user who has
// turned to something else.
func (t *teamworkUI) reviewSpec(name, text string, ask func(approving string) (artifact.Decision, error)) (dec artifact.Decision, ok bool, err error) {
	if t == nil {
		return dec, false, nil
	}
	scoping, revising := t.asked()
	if !scoping || !strings.HasPrefix(strings.ToLower(name), "teamwork") && !strings.HasPrefix(text, "---") {
		return dec, false, nil
	}
	spec, err := t.engine.Vet(text)
	if err == nil {
		err = t.notInWorktrees(spec)
	}
	if problems, unfit := errors.AsType[teamwork.Problems](err); unfit {
		// The user is asked only about a specification that can be run.
		return artifact.Decision{Outcome: artifact.OutcomeChangesRequested, Reason: "kode cannot run this specification yet:\n" + problems.Error()}, true, nil
	}
	if err != nil {
		return dec, true, err
	}
	approving := fmt.Sprintf("It starts at once: up to $%.2f, %d minutes and %d workers at a time, each in a worktree of its own. %s.",
		spec.Budget.USD, spec.Budget.Minutes, spec.MaxParallel, howItAsks)
	if left, err := t.app.runGit(t.ctx, "status", "--porcelain"); err == nil && left != "" {
		approving += fmt.Sprintf(" It starts from your last commit, without the %d changed or new files that you have not committed.", 1+strings.Count(left, "\n"))
	}
	if model := t.app.unpricedModel(); model != "" {
		approving += " The price of " + model + " is not known (/model), so only the tokens and the minutes are limited, and not the money."
	}
	if why, instead := spec.TooSmall(); why != "" {
		approving += " It may be too much for the goal: " + why + ". You could use " + instead + "."
	}
	dec, err = ask(approving)
	if err != nil || dec.Outcome != artifact.OutcomeApproved {
		return dec, true, err
	}
	if why := spec.NeedsUser(); dec.Unasked && why != "" {
		return artifact.Decision{Outcome: artifact.OutcomeChangesRequested, Reason: "nobody is here to approve it, and it " + why + ". Submit it without that, and name what is left out."}, true, nil
	}
	t.mu.Lock()
	t.scoping, t.revising, t.history = false, "", nil
	t.mu.Unlock()
	approve := t.engine.Approve
	if dec.Unasked {
		approve = t.engine.ApproveUnanswered
	}
	id, err := t.approved(revising, text, dec.Mode, approve)
	if err != nil {
		return dec, true, fmt.Errorf("the run did not start: %w", err)
	}
	dec.Next = fmt.Sprintf("The teamwork run %s "+runStarted+". Do not implement anything of it. Tell the user in one or two sentences that it runs, that /teamwork status shows it and that the list of sub-agents (↓) shows its agents, then end your turn.", id)
	return dec, true, nil
}

// unpricedModel is a model that agents use and whose cost cannot be counted, or
// "".
func (a *app) unpricedModel() string {
	for _, role := range []func() (llm.Client, config.ModelSpec, error){a.LLMRouter.Main, a.LLMRouter.Fast} {
		if _, spec, err := role(); err == nil && !(spec.Pricing.InputPer1M > 0 && spec.Pricing.OutputPer1M > 0) {
			return spec.Model
		}
	}
	return ""
}

// approved records the approval with approve and starts the run.
func (t *teamworkUI) approved(revising, text string, mode agent.Mode, approve func(ctx context.Context, id string, version int) error) (id string, err error) {
	version := 1
	if id = revising; id != "" {
		version, err = t.engine.Propose(t.ctx, id, text)
	} else {
		id, err = t.engine.Create(t.ctx, text)
	}
	if err == nil {
		err = approve(t.ctx, id, version)
	}
	if err == nil {
		err = t.drive(id, cmp.Or(mode, agent.ModeDefault))
	}
	return id, err
}

// statusText is how a run stands, in lines.
func (t *teamworkUI) statusText(st teamwork.Status) string {
	var b strings.Builder
	state := string(st.State)
	if run := t.at(); st.State == teamwork.RunRunning && (run == nil || run.id != st.ID) {
		if state = "not finished, /teamwork resume goes on"; t.elsewhere(st) {
			state = "at work in another kode"
		}
	}
	fmt.Fprintf(&b, "%s is %s: %s\n", st.ID, state, ui.ClipOneLine(st.Goal, 160))
	if st.Reason != "" {
		b.WriteString(ui.TermSafe(st.Reason) + "\n")
	}
	for _, m := range st.Milestones {
		fmt.Fprintf(&b, "%s [%s] %s\n", m.ID, m.State, ui.ClipOneLine(m.Goal, 120))
		for _, task := range m.Tasks {
			fmt.Fprintf(&b, "   %s [%s] %s\n", task.ID, task.State, ui.ClipOneLine(task.Title, 110))
		}
	}
	if len(st.Running) > 0 {
		b.WriteString("at work: " + strings.Join(st.Running, ", ") + "\n")
	}
	fmt.Fprintf(&b, "used $%.2f of $%.2f · %s of %s tokens · %d of %d minutes · %d of %d messages\n",
		st.Usage.CostUSD, st.Limits.USD, ui.FormatTokens(int(st.Usage.Counted())), ui.FormatTokens(int(st.Limits.Tokens)),
		int(st.Active.Minutes()), st.Limits.Minutes, st.Messages, st.Limits.Messages)
	if st.Location != "" {
		b.WriteString("files: " + ui.TermSafe(st.Location) + "\n")
	}
	b.WriteString("documents: " + ui.TermSafe(st.Documents))
	for _, c := range st.Choices {
		b.WriteString("\nyou can " + string(c))
	}
	return b.String()
}
