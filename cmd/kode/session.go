package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// activeSession is the persisted identity of the conversation in this
// process: its session row, the revision last saved, and the token usage
// that belongs to it rather than to the whole process.
type activeSession struct {
	mu       sync.Mutex
	id       string
	revision int64
	// name is what the user called the session, "" when they did not.
	name string
	// usageBase is the usage stored with a resumed session; routerBase is the
	// router total when this session started (resume or /clear).
	usageBase      memory.SessionUsage
	routerBase     llm.UsageSummary
	router         *llm.Router
	lastCheckpoint string
	turnCount      int
	turnSnaps      map[int]turnStateSnapshot
	unsaved        bool // the last save failed
}

func newActiveSession() *activeSession {
	return &activeSession{id: memory.NewUUIDv7()}
}

func routerSummary(r *llm.Router) llm.UsageSummary {
	if r == nil {
		return llm.UsageSummary{}
	}
	return r.Summary()
}

// spentHere is what this conversation has used in this process since it was opened, resumed or cleared.
func (s *activeSession) spentHere(r *llm.Router) llm.UsageSummary {
	if r == nil {
		return llm.UsageSummary{}
	}
	s.mu.Lock()
	base := s.routerBase
	s.mu.Unlock()
	return r.Summary().Since(base)
}

// reset starts a new session after /clear.
func (s *activeSession) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startNew("", nil)
}

// startNew gives the conversation hist an identity of its own: usage counts
// from here, and no file checkpoint belongs to it. s.mu is held.
func (s *activeSession) startNew(name string, hist []llm.Message) {
	s.id = memory.NewUUIDv7()
	s.revision = 0
	s.name = name
	s.usageBase = memory.SessionUsage{}
	s.routerBase = routerSummary(s.router)
	s.lastCheckpoint = memory.CheckpointSummary(hist)
	s.turnCount = len(extractHistoryTurns(hist))
	s.turnSnaps = nil
}

// fork is startNew for a copy of the conversation called title. Its turns keep their numbers
// and what they know of the files they changed.
func (s *activeSession) fork(a *app, title string, hist []llm.Message) {
	s.mu.Lock()
	from, turns := s.id, s.turnCount
	s.startNew(forkPrefix+strings.TrimPrefix(ui.TypedText(title), forkPrefix), hist)
	s.turnCount = max(s.turnCount, turns)
	to := s.id
	s.mu.Unlock()
	a.copyCheckpoints(from, to)
}

// copyCheckpoints has /rewind put back files in the session to as it does in from.
func (a *app) copyCheckpoints(from, to string) {
	if err := a.Checkpoints.Fork(from, to); err != nil {
		a.warnOnce("/rewind cannot put back the files of the turns before: " + err.Error())
	}
}

// currentID is the session's id, saved or not.
func (s *activeSession) currentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// savedID is the session's id once it has been saved, which --resume takes.
func (s *activeSession) savedID() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id, s.revision > 0
}

// resumed adopts a stored session, so later saves update it in place and its
// usage keeps counting from what was stored.
func (s *activeSession) resumed(a *app, stored memory.StoredSession) {
	histTurns := len(extractHistoryTurns(stored.History))
	diskMax := 0
	if a != nil && a.Checkpoints != nil {
		diskMax = a.Checkpoints.MaxTurn(stored.Summary.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.router = a.LLMRouter
	s.id = stored.Summary.ID
	s.revision = stored.Revision
	s.name = stored.Summary.Name
	s.usageBase = stored.Summary.Usage
	s.routerBase = routerSummary(s.router)
	s.lastCheckpoint = memory.CheckpointSummary(stored.History)
	s.turnCount = max(histTurns, diskMax)
	s.turnSnaps = nil
}

// countsFrom has the stored usage go on from what the router counts now, after
// it was told what the processes before used.
func (s *activeSession) countsFrom(r *llm.Router) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routerBase = routerSummary(r)
}

// saveBestEffort persists the session after a turn or /compact and records a
// new compaction summary as a memory episode, and reports whether it did.
// Failures never stop the REPL; they are logged and shown once.
func (s *activeSession) saveBestEffort(parentCtx context.Context, a *app, sess *agent.Session) bool {
	if s == nil || a == nil || sess == nil {
		return false
	}
	err := s.save(parentCtx, a, sess)
	if err != nil {
		a.warnLines(a.notSaved(err))
	}
	if err == nil {
		a.currentRemoteSync().WorkChanged(remotesync.DuringTurn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsaved = err != nil
	return err == nil
}

// sessionSaves is how often a turn at work is saved, so that a kill loses no more: the
// files that it has changed stay changed.
const sessionSaves = 10 * time.Second

// whileWorking is a hook for BeforeStep that saves the session in the middle of a
// turn: one in auto mode may last the night, and kode may be killed in it. A save
// writes only what is new.
func (s *activeSession) whileWorking(ctx context.Context, a *app, sess *agent.Session) func() bool {
	save := nowAndThen(a.saveEvery, func(*agent.Member) { s.saveBestEffort(ctx, a, sess) })
	return func() bool { save(nil); return false }
}

// isSaved reports whether the last save worked.
func (s *activeSession) isSaved() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.unsaved
}

func (s *activeSession) save(parentCtx context.Context, a *app, sess *agent.Session) error {
	return s.saveAs(parentCtx, a, sess, sess.History())
}

// saveAs saves the session with hist for its conversation.
func (s *activeSession) saveAs(parentCtx context.Context, a *app, sess *agent.Session, hist []llm.Message) error {
	if len(hist) == 0 {
		return nil
	}
	// On a very busy machine the first save alone, which makes the tables, has
	// taken more than five seconds.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 20*time.Second)
	defer cancel()
	s.recordCheckpoint(ctx, a, hist)
	if a.Sessions == nil {
		return nil
	}

	s.mu.Lock()
	if s.router == nil {
		s.router = a.LLMRouter
	}
	now := routerSummary(s.router)
	in := memory.SaveSessionInput{
		ID:           s.id,
		Revision:     s.revision,
		CWD:          a.Workspace.CWD,
		WorktreeRoot: a.Workspace.WorktreeRoot,
		Name:         s.name,
		Prefix:       sess.Prefix(),
		History:      hist,
		Todos:        a.Todos.MainItems(),
		Mode:         a.Authorizer.Mode(),
		Model:        mainModelOf(s.router),
		Usage: memory.SessionUsage{
			InputTokens:       s.usageBase.InputTokens + now.InputTokens - s.routerBase.InputTokens,
			CachedInputTokens: s.usageBase.CachedInputTokens + now.CachedInputTokens - s.routerBase.CachedInputTokens,
			OutputTokens:      s.usageBase.OutputTokens + now.OutputTokens - s.routerBase.OutputTokens,
		},
	}
	s.mu.Unlock()

	res, err := a.Sessions.Save(ctx, in)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.id, s.revision = res.ID, res.Revision
	turns := s.turnCount
	s.mu.Unlock()
	if in.ID != "" && in.ID != res.ID {
		a.copyCheckpoints(in.ID, res.ID)
	}
	if turns > len(extractHistoryTurns(hist)) {
		if err := a.Checkpoints.KeepTurn(res.ID, turns); err != nil {
			return fmt.Errorf("keep the number of the turn: %w", err)
		}
	}
	if res.Notice != "" {
		a.warnOnce(res.Notice)
	}
	return nil
}

// recordCheckpoint stores each new compaction summary (automatic at 80% or
// /compact) as a memory episode; in sync mode the graph also queues it,
// scrubbed, for kode server.
func (s *activeSession) recordCheckpoint(ctx context.Context, a *app, hist []llm.Message) {
	summary := memory.CheckpointSummary(hist)
	s.mu.Lock()
	if summary == "" || summary == s.lastCheckpoint {
		s.mu.Unlock()
		return
	}
	s.lastCheckpoint = summary
	id := s.id
	s.mu.Unlock()
	if a.MemoryGraph == nil {
		return
	}
	if err := a.MemoryGraph.RecordEpisode(ctx, memory.EpisodeInput{SessionID: id, Content: summary}); err != nil {
		a.warnOnce("compaction summary not saved to memory: " + err.Error())
		return
	}
	if rs := a.currentRemoteSync(); rs != nil {
		rs.Kick()
	}
}

type replSessionController struct {
	session   *agent.Session
	active    *activeSession
	skills    *slash.Catalog
	agents    *agent.CustomAgentsCatalog
	subagents *agent.SubagentExecutor
	app       *app
	mcp       *mcp.Manager
	tools     *tools.Registry
	todos     *tools.TodoStore
	reads     *tools.ReadTracker
	dap       *dap.Manager
	browser   *browser.Manager
	activity  *ui.Activity
	warn      func(string)
	left      func() // the conversation is not this session's any more
}

func (c *replSessionController) ClearHistory(ctx context.Context) (left string) {
	if c.session != nil && c.active != nil && len(c.session.History()) > 0 {
		left = memory.ShortSessionID(c.active.currentID())
	}
	if c.skills != nil {
		if err := c.skills.Reload(); err != nil && c.warn != nil {
			c.warn("skills reload failed, keeping the previous list: " + err.Error())
		}
	}
	if c.agents != nil {
		if err := c.agents.Reload(); err != nil && c.warn != nil {
			c.warn("agents reload failed, keeping the previous list: " + err.Error())
		}
	}
	if c.app != nil {
		c.app.leaveConversation(ctx)
		c.app.Subagents.ReloadCustomAgents()
	}
	// A new session takes the MCP tools connected now (servers trusted,
	// enabled or reconnected during the last one); the old session never saw
	// its prefix change.
	if c.mcp != nil {
		if err := c.mcp.RefreshFrozenTools(c.tools); err != nil && c.warn != nil {
			c.warn("mcp tools refresh failed, keeping the previous list: " + err.Error())
		}
	}
	if c.session != nil {
		if err := c.session.ClearHistory(); err != nil && c.warn != nil {
			c.warn("the conversation is cleared, but " + err.Error())
		}
	}
	if c.todos != nil {
		c.todos.Clear()
	}
	if c.reads != nil {
		c.reads.Reset()
	}
	if c.dap != nil {
		c.dap.Reset()
	}
	if c.browser != nil {
		_ = c.browser.Close()
	}
	if c.activity != nil {
		c.activity.RestoreTodos(nil)
		c.activity.SetDebugPause(ui.DebugPauseState{})
	}
	if c.active != nil {
		c.active.reset()
	}
	if c.left != nil {
		c.left()
	}
	return left
}

type appSessionResumer struct {
	app     *app
	session *agent.Session
	active  *activeSession
	// transcript reprints the restored conversation; nil with -p, whose
	// stdout carries only the answer.
	transcript *ui.Renderer
	// keepsMode puts the user back in the permission mode of the session, and
	// keepsModel gives them the model they had there.
	keepsMode, keepsModel bool
	// opener opens a session that runs in the background; nil where nobody can see it.
	opener *opener
	// moved is what goes on by itself, as the session has just come from another process.
	moved arrival
}

// mainModelOf is the model that the user chose as /model takes it: its name, and its
// level.
func mainModelOf(r *llm.Router) string {
	if r == nil {
		return ""
	}
	m := r.Chosen()
	return strings.TrimSpace(m.Model + " " + m.ReasoningEffort)
}

// goOnWith selects the model that a session used. One that the config does not
// list any more, or that has lost the level, leaves the current one in use.
func (r *appSessionResumer) goOnWith(model string) {
	name, effort, _ := strings.Cut(model, " ")
	if r.app.LLMRouter == nil {
		return
	}
	if _, listed := r.app.LLMRouter.ModelsSnapshot().FindChoice(name); listed {
		_, _, _ = r.app.LLMRouter.SelectMain(name, effort)
	}
}

// resumeAtStart answers --resume. It goes on in the mode and with the model of
// the session unless the command line names one; /resume stays with those the
// user has.
func (r *appSessionResumer) resumeAtStart(ctx context.Context, opts cliOptions) error {
	r.keepsMode, r.keepsModel = opts.PermissionMode == "", strings.TrimSpace(opts.ModelOverride) == ""
	_, err := r.Resume(ctx, opts.ResumeSession)
	r.keepsMode, r.keepsModel = false, false
	if err == nil {
		return nil
	}
	said := withoutInputBox.Replace(err.Error()) // it goes to the shell
	if errors.Is(err, memory.ErrSessionNotFound) {
		said += "; kode without --resume or --continue starts a new one"
	}
	return scrubbedError{msg: said, inner: err}
}

// List is the saved sessions of this directory but the one that is open: as many as
// the store lists, for the picker filters what is typed.
func (r *appSessionResumer) List(ctx context.Context) ([]memory.SessionSummary, error) {
	if r.app == nil || r.app.Sessions == nil {
		return nil, nil
	}
	list, err := r.app.Sessions.ListByCWD(ctx, r.app.Workspace.CWD, math.MaxInt)
	open := r.active.currentID()
	return r.withShared(ctx, r.withAway(ctx, slices.DeleteFunc(list, func(s memory.SessionSummary) bool { return s.ID == open }))), err
}

func (r *appSessionResumer) Resume(ctx context.Context, selector string) (string, error) {
	if r.app == nil || r.app.Sessions == nil || r.session == nil {
		return "", errors.New("session store is not initialized")
	}
	found, err := r.Find(ctx, selector)
	if err != nil {
		return "", err
	}
	elsewhere := ""
	if found.From != "" {
		if found.ID, elsewhere, err = r.takeOver(ctx, found); err != nil {
			return "", err
		}
	}
	if opens, err := r.hold(ctx, found.ID); err != nil || opens {
		return "", err
	}
	// The session is resumed with the tools it had, which may be those of the
	// lead of a team.
	r.app.leaveConversation(ctx)
	if err := r.app.swarm().restore(ctx, found.ID); err != nil {
		r.app.warnOnce("the team of the session: " + err.Error())
	}
	opts := r.session.PrefixOptionsSnapshot()
	if r.app.swarm().Crew() != nil {
		opts.Tools = opts.ToolsLoader() // those of a lead are more than this session began with
	}
	res, err := r.app.Sessions.Resume(ctx, r.app.Workspace.CWD, found.ID, opts)
	if err != nil {
		return "", err
	}
	prefix := res.ActivePrefix
	if r.app.userPrompt != (agent.UserPrompt{}) {
		prefix = r.session.Prefix() // the saved one lacks this command line's text
	}
	r.session.Restore(prefix, res.Session.History)
	r.app.Skills.Resumed(res.Session.History)
	if elsewhere != "" {
		res.Notice = elsewhere
		r.session.AddUserContext(ui.ContextBlock("moved_here", "This conversation "+elsewhere+". Read a file again before you rely on what was said about it."))
	}
	files := res.Session.Summary.UpdatedAt
	if elsewhere != "" {
		files = time.Time{} // those of this machine are others
	}
	r.app.Tools.KnowFrom(res.Session.History, files)
	for _, text := range agent.KeptWords(res.Session.History) {
		r.app.Authorizer.UserSaid(ui.TypedText(text))
	}
	for _, turn := range extractHistoryTurns(res.Session.History) {
		r.app.Authorizer.UserSaid(turn.typed)
	}
	// An error is a mode this version does not know: the current one stays.
	if r.keepsMode && res.Session.Mode != "" {
		if res.Session.Mode != agent.ModeBypass || r.app.Config.Permissions.SkipBypassWarning {
			_ = r.app.Authorizer.SetMode(res.Session.Mode)
		}
	}
	if r.keepsModel {
		r.goOnWith(res.Session.Model)
	}
	if r.app.Todos != nil {
		_ = r.app.Todos.SetMainItems(res.Session.Todos)
	}
	if r.app.activity != nil {
		r.app.activity.RestoreTodos(res.Session.Todos)
	}
	if r.active != nil {
		r.active.resumed(r.app, res.Session)
	}
	if left := r.app.leftOpen(found.ID, res.Session.History); left != "" && !r.moved.Goal && !r.moved.Loop {
		res.Notice = strings.TrimPrefix(res.Notice+" · "+left, " · ")
	}
	defer r.app.swarm().restored(r.moved.Swarm)
	r.moved = arrival{}
	if r.transcript != nil {
		// The notice heads the reprinted conversation, as the result of the
		// command, instead of trailing it.
		r.transcript.CommandResult(res.Notice)
		r.transcript.BlankLine()
		r.transcript.Transcript(res.Session.History, r.app.toolCallLabel)
		if len(res.Session.Todos) > 0 {
			r.transcript.BlankLine()
			r.transcript.TodoList(res.Session.Todos)
		}
		return "", nil
	}
	return res.Notice, nil
}

type sessionCompactorAdapter struct {
	app     *app
	session *agent.Session
	router  *llm.Router
	active  *activeSession
}

func (s sessionCompactorAdapter) Compact(ctx context.Context, focus string) (string, error) {
	before := llm.EstimateMessagesTokens(s.session.History())
	showCompacting(s.app.activity)
	said, err := s.session.Compact(ctx, s.router, focus)
	s.app.activity.Finish()
	if err != nil {
		return "", err
	}
	if head, summary, ok := strings.Cut(said, ":\n"); ok {
		after := llm.EstimateMessagesTokens(s.session.History())
		said = s.app.activity.Fold(fmt.Sprintf("%s: about %s tokens became %s", head, ui.FormatTokens(before), ui.FormatTokens(after)), summary)
	}
	// Saving also records the new checkpoint as a memory episode.
	if s.active != nil {
		s.active.saveBestEffort(ctx, s.app, s.session)
	}
	return said, nil
}
