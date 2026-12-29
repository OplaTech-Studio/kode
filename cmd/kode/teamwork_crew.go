package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// teamworkCrew is the teamwork.Crew of a run.
type teamworkCrew struct {
	app  *app
	tree *teamTree
	mode *agent.OwnMode // the one in which the user has started the run
	// changed is called when an agent starts and when it has ended.
	changed func()

	mu sync.Mutex
	// talked are the conversations of the agents, for a follow-up, saved the
	// revisions of those that were cut off and are kept for the next start, and
	// told is what the user said to one that works.
	talked map[string][]llm.Message
	saved  map[string]int64
	told   map[string][]string
	stops  map[string]func()
}

func newTeamworkCrew(a *app, tree *teamTree, mode *agent.OwnMode, changed func()) *teamworkCrew {
	return &teamworkCrew{app: a, tree: tree, mode: mode, changed: changed, talked: map[string][]llm.Message{}, saved: map[string]int64{}, told: map[string][]string{}, stops: map[string]func(){}}
}

// Run implements teamwork.Crew. The tools of the agent are closed when it has
// answered; its conversation stays for a follow-up.
func (c *teamworkCrew) Run(ctx context.Context, job teamwork.Job) (res teamwork.Result, err error) {
	name := agentLabel(job.Name)
	ctx, stopped, leave := c.enter(ctx, name)
	defer leave()
	history, prompt := c.known(name), job.Prompt
	if !job.FollowUp {
		if history, err = c.cutOff(ctx, name); err != nil {
			return res, err
		}
		if len(history) > 0 {
			prompt = goesOn + prompt
		}
	}
	refused := &refusals{}
	m, err := c.app.Subagents.OpenMember(ctx, agent.MemberSpec{
		Name: name, Once: true, Def: c.definition(name, job), Bounds: boundsOf(job.Access, c.mode),
		Worktree: true, Reopen: c.dirOf(job.Place), History: history,
		Tools:  func(base agent.ToolExecutor) agent.ToolExecutor { return refusalWatcher{base, refused} },
		OnStep: nowAndThen(memberSaves, func(m *agent.Member) { c.keep(context.WithoutCancel(ctx), name, m, true) }),
		OnUsage: func(u llm.TokenUsage, costUSD float64) {
			res.Usage.InputTokens += int64(max(0, u.InputTokens))
			res.Usage.CachedTokens += int64(max(0, u.CachedInputTokens))
			res.Usage.OutputTokens += int64(max(0, u.OutputTokens))
			res.Usage.CostUSD += costUSD
			if job.Spent != nil {
				job.Spent(res.Usage)
			}
		},
	})
	if err != nil {
		return res, err
	}
	defer m.Close(false, "")
	take := func() []string { return c.takeTold(name) }
	out, err := m.Run(ctx, prompt, take)
	for err == nil && out.StoppedByUser && !stopped.Load() {
		out, err = m.Run(ctx, declined, take)
	}
	if noted := c.tree.Note(job.Place.Name, m.Changed()); err == nil {
		err = noted
	}
	res.Answer, res.Blocked = out.FinalMessage.Content, refused.list()
	res.Finished, res.Stopped = err == nil && !out.Incomplete && !stopped.Load(), stopped.Load()
	c.keep(context.WithoutCancel(ctx), name, m, stopped.Load() || err != nil && !refusedForItsText(err))
	return res, lasting(err)
}

// goesOn comes before the prompt of an agent that was cut off.
const goesOn = "You were stopped before you were finished, and this conversation is yours: go on where you were and do not begin again. If you have written files, look at them first. What you are asked, as it stands now:\n\n"

func (c *teamworkCrew) known(name string) []llm.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.talked[name]
}

// cutOff is the conversation of an agent whose last job was cut off, if any.
func (c *teamworkCrew) cutOff(ctx context.Context, name string) ([]llm.Message, error) {
	stored, err := c.app.Sessions.Load(ctx, c.tree.dir, c.tree.name+"."+name)
	if errors.Is(err, memory.ErrSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the saved conversation of %s: %w", name, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved[name] = stored.Revision
	return stored.History, nil
}

// refusedForItsText reports whether the provider did not take a conversation as
// it is. It would refuse it again.
func refusedForItsText(err error) bool {
	api, ok := errors.AsType[*llm.APIError](err)
	return ok && slices.Contains([]int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}, api.StatusCode)
}

// keep holds on to what an agent has said. What it did before it was cut off is
// paid for, so that is saved until it has answered.
func (c *teamworkCrew) keep(ctx context.Context, name string, m *agent.Member, cut bool) {
	c.mu.Lock()
	c.talked[name] = m.History()
	revision := c.saved[name]
	c.mu.Unlock()
	id, err := c.tree.name+"."+name, error(nil)
	if !cut {
		err, revision = c.app.Sessions.Delete(ctx, c.tree.dir, id, revision), 0
	} else {
		var res memory.SaveResult
		res, err = c.app.Sessions.Save(ctx, memory.SaveSessionInput{
			ID: id, Revision: revision, CWD: c.tree.dir, WorktreeRoot: c.app.Workspace.WorktreeRoot,
			Name: name, Prefix: m.Prefix(), History: m.History(),
		})
		revision = res.Revision
	}
	if err != nil {
		c.app.notice(fmt.Sprintf("teamwork: the conversation of %s was not kept: %v", name, err))
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved[name] = revision
}

// lasting marks an error that trying again would not mend.
func lasting(err error) error {
	if lasts(err) {
		return teamwork.LastingError{Err: err}
	}
	return err
}

func lasts(err error) bool {
	_, refused := errors.AsType[*llm.APIError](err)
	_, unsent := errors.AsType[agent.NotSentError](err)
	return refused && !httpclient.IsRetryableError(err) || unsent || errors.Is(err, llm.ErrSpendCap) || errors.Is(err, llm.ErrNoAPIKey)
}

// agentLabel is a job's name as the list of sub-agents and the rules for names
// of agents can take it.
func agentLabel(name string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return '-'
	}, name), "-")
}

// roleModels are the roles that the fast model is good enough for, and those
// that few requests go to and that all others depend on.
var roleModels = map[teamwork.Role]string{
	teamwork.RoleExplorer:     llm.TierFast,
	teamwork.RoleOrchestrator: llm.TierStrong,
	teamwork.RoleCritic:       llm.TierStrong,
	teamwork.RoleChallenger:   llm.TierStrong,
	teamwork.RoleAuditor:      llm.TierStrong,
}

func (c *teamworkCrew) definition(name string, job teamwork.Job) agent.CustomAgent {
	history := ""
	if len(job.Access.Forbidden) > 0 {
		history = " Git cannot show you any history here (log, show, diff, checkout), because it holds forbidden files too."
	}
	return agent.CustomAgent{
		Name: name, Model: roleModels[job.Role], MaxSteps: job.MaxSteps, ReadOnly: len(job.Access.Owned) == 0,
		Body: fmt.Sprintf("You are the %s of a project that kode runs in steps. Each message to you holds all that you need for one step and says what to answer.", strings.ReplaceAll(string(job.Role), "_", " ")) + history,
	}
}

// boundsOf holds the tools of an agent to what the engine gives it.
func boundsOf(access teamwork.Access, mode *agent.OwnMode) agent.Bounds {
	return agent.Bounds{
		Refuse:    func(rel string) string { return refusedBy(access, rel) },
		Forbidden: access.Forbidden,
		NoNetwork: !access.Network,
		Approved:  approvedFor(access),

		Mode: mode,
	}
}

// approvedFor tells whoever judges a command in place of the user what the
// approved specification allows. Without network access it is not asked.
func approvedFor(access teamwork.Access) string {
	if !access.Network {
		return ""
	}
	return "/teamwork: I approved the specification of this run, and allow_network: true in it. Its commands and tests may use the network, and open ports and start servers on this machine."
}

func refusedBy(access teamwork.Access, rel string) string {
	if err := access.MayWrite(rel); err != nil {
		return err.Error()
	}
	return ""
}

func (c *teamworkCrew) dirOf(place teamwork.Place) string {
	if place.Name == "" {
		return c.tree.ResultDir()
	}
	return c.tree.Dir(place.Name)
}

// declined goes to an agent whose call the user has not allowed, without a word
// why. It did not stop the agent.
const declined = "Go on with your task. The user did not allow your last call: do it another way, or give the answer that you were asked for and say in it what you could not do."

// enter lists name among those at work until leave is called. stopped is set when
// the user ends it.
func (c *teamworkCrew) enter(ctx context.Context, name string) (_ context.Context, stopped *atomic.Bool, leave func()) {
	ctx, stop := context.WithCancel(ctx)
	stopped = &atomic.Bool{}
	c.mu.Lock()
	c.stops[name] = func() { stopped.Store(true); stop() }
	c.mu.Unlock()
	c.changed()
	return ctx, stopped, func() {
		stop()
		c.mu.Lock()
		delete(c.stops, name)
		delete(c.told, name)
		c.mu.Unlock()
		c.changed()
	}
}

// working are the names of those at work.
func (c *teamworkCrew) working() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Collect(maps.Keys(c.stops))
}

// tell gives a working agent what the user says to it.
func (c *teamworkCrew) tell(name, text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stops[name] == nil {
		return false
	}
	c.told[name] = append(c.told[name], text)
	return true
}

func (c *teamworkCrew) takeTold(name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	said := c.told[name]
	delete(c.told, name)
	return said
}

// stop ends a working agent; the run then decides what comes of its job.
func (c *teamworkCrew) stop(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	stop := c.stops[name]
	if stop != nil {
		stop()
	}
	return stop != nil
}

// refusals collects what an agent tried and was not allowed to do.
type refusals struct {
	mu    sync.Mutex
	calls []string
}

func (r *refusals) add(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *refusals) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// refusalWatcher notes what is refused. It leaves out the tools for the memory of
// the project: what one agent writes there would reach those that judge its work,
// and stay when the run is over.
type refusalWatcher struct {
	agent.ToolExecutor
	seen *refusals
}

func isMemoryTool(name string) bool { return strings.HasPrefix(name, "memory_") }

func (w refusalWatcher) Specs() []llm.ToolSpec {
	return slices.DeleteFunc(slices.Clone(w.ToolExecutor.Specs()), func(sp llm.ToolSpec) bool { return isMemoryTool(sp.Name) })
}

func (w refusalWatcher) Execute(ctx context.Context, name string, args json.RawMessage) (agent.ToolResult, error) {
	if isMemoryTool(name) {
		return agent.ToolResult{Content: "the agents of a run have no memory tools", IsError: true}, nil
	}
	res, err := w.ToolExecutor.Execute(ctx, name, args)
	if res.IsError && strings.Contains(res.Content, agent.OutOfBounds) {
		_, label := w.Risk(name, args)
		w.seen.add(ui.ClipOneLine(label+": "+res.Content, 300))
	}
	return res, err
}
