package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const swarmUsage = "usage: /swarm [members=<n>] [usd=<amount>] [minutes=<n>] [tokens=<n>] <goal> · /swarm board · /swarm status · /swarm pause · /swarm stop [member] · /swarm resume [usd=<amount>] [minutes=<n>] [tokens=<n>]"

// swarm is /swarm: a team whose lead is this session. The members work beside
// it; what they write to the lead wakes the session when it waits for the user.
type swarm struct {
	ctx     context.Context // of the session
	app     *app
	store   *team.Store
	session *agent.Session
	active  *activeSession

	mail    chan struct{} // see Ready
	changed chan struct{}

	mu   sync.Mutex
	crew *team.Crew // nil without a team
	done string     // how many of its tasks are, such as "2/3"
	// doneAt is when the last of them was, zero while one is open.
	doneAt time.Time
	// stuck is a task that is blocked although the lead has answered since, so only the user can
	// help, and what it needs; nil for none.
	stuck *team.Task
	host  *teamHost
	end   func() error
	// gone is closed once the last team, a member of which did not stop in time, has ended.
	gone chan struct{}
	// seen is the last message taken for the lead, kept is the last one that
	// entered its conversation, and read is the last one marked in the store.
	seen, kept, read int64
}

func newSwarm(ctx context.Context, a *app, session *agent.Session, active *activeSession) *swarm {
	return &swarm{
		ctx: ctx, app: a, session: session, active: active,
		store: team.NewStore(a.StateDB, time.Now, scrubSecretsOnly),
		mail:  make(chan struct{}, 1), changed: make(chan struct{}, 1),
	}
}

// swarm is nil with -p, and until the session is open. All its methods take
// that for a session without a team.
func (a *app) swarm() *swarm { return a.swarmRef.Load() }

// Crew returns the team of the session, or nil.
func (s *swarm) Crew() *team.Crew {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crew
}

func signalOn(ch chan struct{}) func() {
	return func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// waitGone waits until an earlier team whose member did not stop in time has released its lock.
func (s *swarm) waitGone(ctx context.Context) error {
	s.mu.Lock()
	gone := s.gone
	s.mu.Unlock()
	if gone == nil {
		return nil
	}
	select {
	case <-gone:
		s.mu.Lock()
		if s.gone == gone {
			s.gone = nil
		}
		s.mu.Unlock()
		return nil
	case <-ctx.Done():
		return fmt.Errorf("a member of the team is still stopping: %w", ctx.Err())
	case <-s.ctx.Done():
		return fmt.Errorf("a member of the team is still stopping: %w", s.ctx.Err())
	}
}

func (s *swarm) hasGone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone != nil
}

// open makes run the team of the session.
func (s *swarm) open(ctx context.Context, run team.Run) error {
	if err := s.waitGone(ctx); err != nil {
		return err
	}
	dir, unlock, err := s.app.teamDir(run.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	host := &teamHost{app: s.app, run: run, dir: dir, wake: signalOn(s.mail), refresh: signalOn(s.changed), saved: map[string]int64{}}
	crew, err := team.NewCrew(ctx, s.store, host, run)
	if err != nil {
		cancel()
		unlock()
		return err
	}
	var showing sync.WaitGroup
	showing.Go(func() {
		defer crash.Recover()
		s.showBoard(ctx, crew)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crew, s.host = crew, host
	s.end = func() (err error) {
		cancel()
		wait, stop := context.WithTimeout(context.WithoutCancel(s.ctx), taskStopTimeout)
		defer stop()
		letGo := func() {
			showing.Wait()
			host.suspend()
			unlock()
		}
		if crew.Wait(wait) == nil {
			letGo()
			return nil
		}
		err = errors.New("a member of the team is still stopping")
		s.app.warnOnce(err.Error())
		gone := make(chan struct{})
		s.mu.Lock()
		s.gone = gone
		s.mu.Unlock()
		go func() { // nobody else may work in its worktree before
			defer crash.Recover()
			defer close(gone)
			_ = crew.Wait(context.WithoutCancel(s.ctx))
			letGo()
		}()
		return err
	}
	return nil
}

// leave lets go of the team, which waits for the next time the session is
// opened, unless it has ended.
func (s *swarm) leave() { _ = s.letGo() /* the user was told */ }

// letGo is leave, with an error when a member still works although its time to stop is over.
func (s *swarm) letGo() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	end, gone := s.end, s.gone
	s.crew, s.host, s.end, s.done, s.doneAt, s.stuck, s.seen, s.kept, s.read = nil, nil, nil, "", time.Time{}, nil, 0, 0, 0
	s.mu.Unlock()
	if end != nil {
		return end()
	}
	if gone == nil {
		return nil
	}
	select {
	case <-gone:
		s.mu.Lock()
		if s.gone == gone {
			s.gone = nil
		}
		s.mu.Unlock()
		return nil
	default:
		return errors.New("a member of the team is still stopping")
	}
}

// restore opens the team that a saved session has, for the session to be
// resumed with the tools of its lead. Its members wait for the user.
func (s *swarm) restore(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	s.leave()
	run, err := s.store.LatestRun(ctx, sessionID)
	if errors.Is(err, team.ErrNotFound) || err == nil && run.State != team.RunActive {
		return nil
	}
	if err != nil {
		return err
	}
	return s.open(ctx, run)
}

// reopen leaves the running crew and opens run again while keeping what the lead has read.
func (s *swarm) reopen(ctx context.Context, run team.Run) error {
	s.mu.Lock()
	seen, kept, read := s.seen, s.kept, s.read
	s.mu.Unlock()
	s.leave()
	if err := s.open(ctx, run); err != nil {
		return err
	}
	s.mu.Lock()
	s.seen, s.kept, s.read = seen, kept, read
	s.mu.Unlock()
	return nil
}

// restored is called once the conversation of the lead is back. goesOn says that the team does not
// wait for the user.
func (s *swarm) restored(goesOn bool) {
	if crew := s.Crew(); crew != nil {
		s.mu.Lock()
		s.seen = team.LastLetter(s.session.History())
		s.kept = s.seen
		s.mu.Unlock()
		s.turnEnded(s.ctx, false, false) // what it waited for the user with, it still does
		if crew.Paused() && !goesOn {
			left := "waits: /swarm resume lets it go on"
			if crew.Limited() {
				left = "is paused at its limit: /swarm resume with a higher limit lets it go on"
			} else if tasks, err := crew.Tasks(s.ctx); err == nil && len(tasks) > 0 && !slices.ContainsFunc(tasks, func(t team.Task) bool { return t.State != team.TaskCompleted && t.State != team.TaskCancelled }) {
				left = "has done all its tasks"
			}
			s.app.notice("the team of this session " + left + ", /swarm status shows it")
		}
	}
}

// showBoard keeps the pinned list and the footer at the state of the board. It
// has a goroutine of its own, as the output may be held by a dialog.
func (s *swarm) showBoard(ctx context.Context, crew *team.Crew) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.changed:
		}
		tasks, err := crew.Tasks(ctx)
		if err != nil {
			continue
		}
		over := slices.DeleteFunc(slices.Clone(tasks), func(t team.Task) bool { return !t.State.Over() })
		s.mu.Lock()
		if s.done = fmt.Sprintf("%d/%d", len(over), len(tasks)); len(over) < len(tasks) {
			s.doneAt = time.Time{}
		} else if s.doneAt.IsZero() {
			s.doneAt = time.Now()
		}
		if s.stuck != nil && !slices.ContainsFunc(tasks, func(t team.Task) bool { return t.ID == s.stuck.ID && t.State == team.TaskBlocked }) {
			s.stuck = nil
		}
		s.mu.Unlock()
		s.app.activity.SetBoard(boardItems(tasks), crew.Working() > 0)
		if s.app.footerChanged != nil {
			s.app.footerChanged()
		}
	}
}

func boardItems(tasks []team.Task) []ui.TodoItem {
	items := make([]ui.TodoItem, 0, len(tasks))
	for _, t := range tasks {
		it := ui.TodoItem{ID: strconv.Itoa(t.ID), Content: fmt.Sprintf("%d. %s", t.ID, t.Title), Status: ui.TodoPending}
		switch t.State {
		case team.TaskCompleted:
			it.Status = ui.TodoCompleted
		case team.TaskInProgress, team.TaskClaimed:
			it.Status = ui.TodoInProgress
		case team.TaskBlocked, team.TaskFailed, team.TaskCancelled:
			it.Content += " (" + string(t.State) + ")"
		}
		if t.Owner != "" {
			it.Content += " · " + t.Owner
		}
		items = append(items, it)
	}
	return items
}

// Ready implements wakeSource.
func (s *swarm) Ready() <-chan struct{} { return s.mail }

// Take implements wakeSource: the mail for the lead, as a turn of its own. After
// a restart nothing begins by itself, so it waits for the user too. At a limit
// the lead still sums up.
func (s *swarm) Take() (sentLine, bool) {
	if crew := s.Crew(); crew == nil || crew.Paused() && !crew.Limited() {
		return sentLine{}, false
	}
	mail := s.takeMail()
	return sentLine{text: strings.Join(mail, "\n\n"), fromTeam: true}, len(mail) > 0
}

// takeMail returns the messages to the lead that its conversation does not have
// yet, and shows what they are about.
func (s *swarm) takeMail() []string {
	crew := s.Crew()
	if crew == nil {
		return nil
	}
	s.mu.Lock()
	mail, err := crew.LeadMail(s.ctx, s.seen)
	if len(mail) > 0 {
		s.seen = mail[len(mail)-1].ID
	}
	s.mu.Unlock() // the line under the input box, drawn with the notice, asks for the team
	if err != nil {
		s.app.warnOnce("the mail of the team: " + err.Error())
	}
	var letters []string
	for _, m := range mail {
		letters = append(letters, team.Letter(m))
	}
	if len(mail) > 0 {
		s.app.notice(team.News(mail))
	}
	return letters
}

// stuckOn is what the team waits for the user with, or "".
func (s *swarm) stuckOn() string {
	crew := s.Crew()
	if crew == nil || crew.Ended() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.stuck != nil:
		return strings.TrimSuffix("blocked: "+s.stuck.Title+": "+s.stuck.Note, ": ")
	case crew.Limited():
		return "the team is paused at its limit; /swarm resume with a higher usd=, minutes= or tokens= goes on"
	}
	return ""
}

// turnEnded records which mail the lead has read, once that is in its saved
// conversation, and which task it could not help with.
func (s *swarm) turnEnded(ctx context.Context, saved, entered bool) {
	crew := s.Crew()
	if crew == nil {
		return
	}
	tasks, err := crew.Tasks(context.WithoutCancel(ctx))
	if err != nil {
		s.app.warnOnce("the board of the team: " + err.Error())
	}
	var last int64
	if !entered && s.session != nil {
		last = team.LastLetter(s.session.History())
	}
	s.mu.Lock()
	s.stuck = nil
	if at := slices.IndexFunc(tasks, func(t team.Task) bool { return t.State == team.TaskBlocked }); at >= 0 {
		s.stuck = &tasks[at]
	}
	if entered {
		s.kept = max(s.kept, s.seen)
	} else {
		s.kept = max(s.kept, last)
		s.seen = s.kept
	}
	toMark, news := s.kept, saved && s.kept > s.read
	s.mu.Unlock()
	if !news {
		return
	}
	if err := crew.LeadRead(context.WithoutCancel(ctx), toMark); err != nil {
		s.app.warnOnce("the mail of the team: " + err.Error())
		return
	}
	s.mu.Lock()
	if s.crew == crew {
		s.read = max(s.read, toMark)
	}
	s.mu.Unlock()
}

// used counts a request of the lead against the limits of the team.
func (s *swarm) used(u llm.TokenUsage, costUSD float64) {
	if crew := s.Crew(); crew != nil {
		crew.LeadUsed(u, costUSD)
	}
}

// footer says how many members are at work, or "".
func (s *swarm) footer() string {
	crew := s.Crew()
	if crew == nil {
		return ""
	}
	if at, all := crew.Working(), crew.Size(); all > 0 {
		return fmt.Sprintf("team: %d of %d working", at, all)
	}
	return ""
}

// brief is how the tasks stand, or "" without a team.
func (s *swarm) brief() string {
	if s.Crew() == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace("swarm " + s.done)
}

// finished says that the team has done all its tasks since then, "" when it has not.
func (s *swarm) finished(since time.Time) string {
	crew := s.Crew()
	if crew == nil || crew.Working() > 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.doneAt.After(since) {
		return ""
	}
	return "the team has done its tasks, " + strings.Replace(s.done, "/", " of ", 1)
}

// command is /swarm.
func (s *swarm) command(ctx context.Context, args string) (slash.Result, error) {
	if s.Crew() == nil && s.hasGone() {
		if err := s.waitGone(ctx); err != nil {
			return slash.Result{}, err
		}
		if err := s.restore(ctx, s.active.currentID()); err != nil {
			return slash.Result{}, err
		}
		if s.Crew() != nil {
			s.mu.Lock()
			s.seen = team.LastLetter(s.session.History())
			s.kept = s.seen
			s.mu.Unlock()
		}
	}
	verb, rest, _ := strings.Cut(args, " ")
	crew := s.Crew()
	if verb == "board" && strings.TrimSpace(rest) == "" {
		return s.app.showBoard(ctx, swarmBoardKind, func() (string, error) {
			res, err := s.command(ctx, "status")
			return res.Output, err
		})
	}
	switch verb {
	case "", "status":
		if crew == nil {
			return slash.Result{Output: "no team in this session\n" + swarmUsage}, nil
		}
		out, err := crew.Status(ctx)
		return slash.Result{Output: out}, err
	case "stop":
		name := strings.TrimPrefix(strings.TrimSpace(rest), "@")
		if name == "" && s.app.dropGoOn != nil {
			s.app.dropGoOn() // the lead has nothing to go on with
		}
		return s.stop(ctx, name)
	case "pause":
		if strings.TrimSpace(rest) == "" {
			return s.pause(ctx)
		}
	case "resume":
		return s.resume(ctx, rest)
	}
	return s.start(ctx, args)
}

// membersStop is said first, since git takes its time on a busy machine.
const membersStop = "the members stop and what they are at is saved"

// pause cuts off what the members are at. A crew opened again finds every member
// from before and waits until Resume, as after a restart, so that their tasks and
// conversations stay theirs.
func (s *swarm) pause(ctx context.Context) (slash.Result, error) {
	crew := s.Crew()
	switch {
	case crew == nil || crew.Ended():
		return slash.Result{}, errors.New("no team is at work")
	case crew.Limited():
		return slash.Result{}, errors.New("the team is paused at its limit: /swarm resume with a higher limit lets it go on")
	case crew.Paused():
		return slash.Result{Output: "the team waits already: /swarm resume lets it go on"}, nil
	case crew.Size() == 0:
		// A crew with no member has nothing that waits, so it could not keep the
		// pause for a member the lead starts later.
		return slash.Result{}, errors.New("the team has no member at work: /swarm stop ends it")
	}
	run := crew.Run()
	s.app.notice(membersStop)
	if err := s.reopen(ctx, run); err != nil {
		return slash.Result{}, err
	}
	return slash.Result{Output: "the team is paused: /swarm resume lets it go on"}, nil
}

// resume lets a team go on that a restart or a limit has paused, with the limits
// that args change.
func (s *swarm) resume(ctx context.Context, args string) (slash.Result, error) {
	crew := s.Crew()
	if crew == nil || !crew.Paused() {
		return slash.Result{}, errors.New("no team waits in this session")
	}
	run := crew.Run()
	limits, rest, err := parseTeamLimits(args, run.Limits)
	if err != nil {
		return slash.Result{}, err
	}
	if rest != "" {
		return slash.Result{}, errors.New(swarmUsage)
	}
	higher := limits != run.Limits
	run.Limits = limits
	over, _, err := s.store.Reached(ctx, run)
	if err != nil {
		return slash.Result{}, err
	}
	if over != "" {
		return slash.Result{}, fmt.Errorf("%s: set a higher limit, as in /swarm resume usd=<amount>, minutes=<n> or tokens=<n>", over)
	}
	if higher {
		if err := s.store.SetLimits(ctx, run.ID, limits); err != nil {
			return slash.Result{}, err
		}
	}
	if higher || crew.Limited() { // the members of the old crew are gone, their work is not
		if err := s.reopen(ctx, run); err != nil {
			return slash.Result{}, err
		}
		crew = s.Crew()
	}
	crew.Resume()
	// Mail that waited while the user had the team paused wakes the lead now.
	signalOn(s.mail)()
	note := "the team goes on"
	if ends := limits.Ends(); ends != "" {
		note += "; it pauses at " + ends
	}
	return slash.Result{Output: note}, nil
}

func (s *swarm) stop(ctx context.Context, name string) (slash.Result, error) {
	crew := s.Crew()
	switch {
	case crew == nil || crew.Ended():
		return slash.Result{}, errors.New("no team is at work")
	case name == "":
		s.app.notice(membersStop)
		out, err := crew.End(ctx, team.ByUser)
		return slash.Result{Output: strings.TrimSpace("the team has ended\n" + out)}, err
	case !crew.Stop(name):
		return slash.Result{}, fmt.Errorf("no member %q is at work", ui.TermSafe(name))
	}
	return slash.Result{Output: name + " stops; its tasks go back to the board"}, nil
}

// startNote says what ends the team, and what is not known about that.
func (s *swarm) startNote(l team.Limits) string {
	note := fmt.Sprintf("at most %d members", l.Members)
	if ends := l.Ends(); ends != "" {
		note += "; it pauses at " + ends
	}
	main := s.app.LLMRouter.ModelsSnapshot().Main
	if l.CostUSD > 0 && main.Pricing.InputPer1M <= 0 && main.Pricing.OutputPer1M <= 0 {
		note += fmt.Sprintf("\nthe price of %s is not known: its requests count for the $%.2f only if the provider says what they cost", main.Model, l.CostUSD)
	}
	return note
}

// start begins a session with a team, which goes on with this conversation. The
// tools of the lead are part of what every request begins with, and that never
// changes within a session.
func (s *swarm) start(ctx context.Context, args string) (slash.Result, error) {
	if crew := s.Crew(); crew != nil && !crew.Ended() {
		return slash.Result{}, errors.New("this session has a team already · /swarm status · /swarm stop")
	}
	if run := s.app.teamwork().at(); run != nil {
		return slash.Result{}, fmt.Errorf("%s is at work in this session: /teamwork pause, or start the team in another one", run.id)
	}
	cfg := s.app.Config.Team
	limits, goal, err := parseTeamLimits(args, team.Limits{Members: cfg.MaxMembers, Messages: cfg.MaxMessages, InputTokens: cfg.MaxInputTokens, CostUSD: cfg.MaxCostUSD, Minutes: cfg.MaxMinutes})
	if err != nil {
		return slash.Result{}, err
	}
	if goal == "" {
		return slash.Result{}, errors.New(swarmUsage)
	}
	said := "kode leads the team from this conversation"
	if len(s.session.History()) > 0 {
		if err := s.active.save(ctx, s.app, s.session); err != nil {
			return slash.Result{}, fmt.Errorf("no team, because this session could not be saved: %w", err)
		}
		said = "the team has a session of its own, which begins with this conversation; /resume " + memory.ShortSessionID(s.active.currentID()) + " goes back to the one without a team"
		s.active.mu.Lock()
		s.active.startNew("team: "+ui.ClipOneLine(goal, 60), s.session.History())
		s.active.mu.Unlock()
	}
	s.leave()
	run := team.Run{ID: strings.ToLower(rand.Text()[:10]), Kind: "swarm", SessionID: s.active.currentID(), Goal: goal, State: team.RunActive, Limits: limits}
	if err := s.store.CreateRun(ctx, run); err != nil {
		return slash.Result{}, err
	}
	if err := s.open(ctx, run); err != nil {
		return slash.Result{}, err
	}
	prefix, err := agent.CapturePrefixSnapshot(s.session.PrefixOptionsSnapshot())
	if err != nil {
		return slash.Result{}, err
	}
	s.session.Restore(prefix, s.session.History())
	prompt := leadPrompt(goal, limits)
	// The members begin while the first turn of the lead still runs. If kode is
	// killed in it, the team can only be found through the session.
	asked := append(s.session.History(), llm.Message{Role: llm.RoleUser, Content: prompt})
	if err := s.active.saveAs(ctx, s.app, s.session, asked); err != nil {
		s.app.warnLines(s.app.notSaved(err))
	}
	return slash.Result{Output: said + "\n" + s.startNote(limits) + "\n/swarm board shows the team", AgentPrompt: prompt}, nil
}

// parseTeamLimits takes name=value words from the front of args, which change l,
// and returns the rest.
func parseTeamLimits(args string, l team.Limits) (_ team.Limits, rest string, err error) {
	goal := strings.TrimSpace(args)
	for {
		word, rest, _ := strings.Cut(goal, " ")
		name, value, ok := strings.Cut(word, "=")
		if !ok || !slices.Contains([]string{"members", "usd", "minutes", "tokens"}, name) {
			break
		}
		want := "a whole number of at least 1"
		n, err := strconv.Atoi(value)
		bad := err != nil || n < 1 || n > 1e6 && name != "tokens"
		switch name {
		case "members":
			l.Members = n
		case "minutes":
			l.Minutes = n
		case "tokens":
			l.InputTokens = n
		case "usd":
			want = "a number above 0"
			l.CostUSD, err = strconv.ParseFloat(value, 64)
			bad = err != nil || !(l.CostUSD > 0) || l.CostUSD > 1e6
		}
		if bad {
			return l, "", fmt.Errorf("%s: want %s · %s", ui.TermSafe(word), want, swarmUsage)
		}
		goal = strings.TrimSpace(rest)
	}
	return l, goal, nil
}

// leadPrompt is the message that makes the session the lead of a team.
func leadPrompt(goal string, l team.Limits) string {
	return fmt.Sprintf(ui.SwarmOpening+`

<goal>
%s
</goal>

How to lead it:
1. Look around first, only as far as you need to split the work. If it is small, or each step needs the one before, say so and do it yourself without a team: an app of 2000 lines took one agent 12 minutes, and a team of three half an hour and three times the money.
2. Say in a few lines who will do what. Then start the members (team_spawn): three unless there is a reason for another number, and never more than %d. Name each for what it does. After that put the tasks on the board (task_create), each with its owner: a task cannot have an owner that is not there yet.
3. A member knows only its role and its tasks. Put in the paths, the question, what to leave out, what memory says about it and what the result has to look like. A member that changes files needs owns; no two own the same file. What is completed comes into the worktrees of the others by itself; a task that cannot even begin without the files of another gets depends_on.
4. Do not do the work of a member yourself. When there is nothing to do for you, end your turn: their mail wakes you when they are done, or at once when one asks or is stuck. Do not ask how it goes.
5. When a task is blocked or failed, change it, hand it to another member, or cancel it and say why.
6. At the end look at what they handed in and run the tests on it (team_result): your own checkout does not have it. Check what they say against its evidence. Then put it there (team_result with into_checkout), unless I want to look first, and end the team (team_shutdown). Report: what is found or done, with the evidence; what is only an opinion; where members disagree; what is not done; what it used (team_status).

Every message and every member costs tokens. %s`, goal, l.Members, ui.MyLanguage)
}

// tellAgent sends what the user typed in the view of a sub-agent or a member to
// it.
func (a *app) tellAgent(name, text string) bool {
	crew := a.swarm().Crew()
	told := crew != nil && crew.Tell(name, text) || a.teamwork().tell(name, text) || a.Subagents.TellSubagent(name, text)
	if told {
		a.Authorizer.UserSaid(text)
	}
	return told
}

// stopAgent ends the sub-agent or member called name.
func (a *app) stopAgent(name string) bool {
	crew := a.swarm().Crew()
	return crew != nil && crew.Stop(name) || a.teamwork().stop(name) || a.Subagents.StopSubagent(name)
}
