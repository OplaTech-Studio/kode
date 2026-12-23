package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// maxKeptTasks is how many finished tasks can still be sent a message; the
	// one that rested longest goes first.
	maxKeptTasks = 8
	// maxNamedChanges is how many changed files a task's result names.
	maxNamedChanges = 20
)

// taskRun is one task sub-agent: what its first turn settled and, once that
// turn ended, what it needs to take another message.
type taskRun struct {
	name     string
	agent    string // the custom agent it runs as, or ""
	isolated bool   // it runs in a git worktree of its own
	worktree string // where that is
	session  *Session
	carry    any // see SubagentScope.Carry
}

// keptTasks holds the finished tasks of the session, oldest first. A task
// that is running is not in it, so it cannot be sent a message meanwhile.
type keptTasks struct {
	mu   sync.Mutex
	runs []*taskRun
}

func (k *keptTasks) put(run *taskRun) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.runs = append(k.runs, run)
	k.runs = slices.Delete(k.runs, 0, max(0, len(k.runs)-maxKeptTasks))
}

func (k *keptTasks) take(name string) (*taskRun, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	i := slices.IndexFunc(k.runs, func(run *taskRun) bool { return run.name == name })
	if i < 0 {
		return nil, false
	}
	run := k.runs[i]
	k.runs = slices.Delete(k.runs, i, i+1)
	return run, true
}

func (k *keptTasks) names() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	names := make([]string, len(k.runs))
	for i, run := range k.runs {
		names[i] = run.name
	}
	return names
}

func (k *keptTasks) clear() {
	k.mu.Lock()
	k.runs = nil
	k.mu.Unlock()
}

// taskFor returns the finished task that args resumes, or a new one, and the
// custom agent it runs as. refused says why there is none.
func (s *SubagentExecutor) taskFor(args taskArgs) (run *taskRun, def *CustomAgent, refused string) {
	name, custom := strings.TrimSpace(args.Resume), strings.TrimSpace(args.Agent)
	run = &taskRun{agent: custom, isolated: args.Worktree}
	if name != "" {
		kept, ok := s.kept.take(name)
		if !ok {
			return nil, nil, s.noSuchTask(name)
		}
		if (custom != "" && custom != kept.agent) || (args.Worktree && !kept.isolated) {
			s.kept.put(kept)
			return nil, nil, fmt.Sprintf("%s goes on as the agent and in the place it started; leave agent and worktree out, or start a new task", kept.name)
		}
		run = kept
	}
	if run.agent == "" {
		return run, nil, ""
	}
	found, ok := s.lookupCustomAgent(run.agent)
	if !ok {
		return nil, nil, fmt.Sprintf("unknown or unavailable custom agent %q", ui.TermSafe(run.agent))
	}
	return run, &found, ""
}

func (s *SubagentExecutor) noSuchTask(name string) string {
	msg := fmt.Sprintf("no finished task %q to resume", ui.TermSafe(name))
	if names := s.kept.names(); len(names) > 0 {
		return msg + "; there is " + strings.Join(names, ", ")
	}
	return msg + "; start a new one"
}

// changedFiles collects the files a sub-agent changed with its file tools.
type changedFiles struct {
	mu    sync.Mutex
	paths map[string]bool
}

func (c *changedFiles) add(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paths == nil {
		c.paths = make(map[string]bool)
	}
	c.paths[path] = true
}

// taskFooter tells the parent what the task changed, whatever its answer
// claims, and how to send it another message.
func (c *changedFiles) taskFooter(name string, readOnly bool) string {
	c.mu.Lock()
	paths := slices.Sorted(maps.Keys(c.paths))
	c.mu.Unlock()
	changes := "changed no files with its file tools"
	switch n := len(paths); {
	case readOnly && n == 0:
		changes = "ran read-only"
	case n > maxNamedChanges:
		changes = fmt.Sprintf("changed %s and %d more files", strings.Join(paths[:maxNamedChanges], ", "), n-maxNamedChanges)
	case n > 0:
		changes = "changed " + strings.Join(paths, ", ")
	}
	return fmt.Sprintf("\n[%s %s; resume %q to follow up]", name, ui.TermSafe(changes), name)
}

// taskPlace is where a task works: the tools it uses there and the skills
// they offer.
type taskPlace struct {
	tools  ToolExecutor
	skills func() []SkillSummary
	dir    string // its git worktree, or "" for the workspace of the session
	close  func() error
}

// openTaskPlace opens the place of run: a new worktree, the one it had, or the
// workspace of the session.
func (s *SubagentExecutor) openTaskPlace(ctx context.Context, run *taskRun, auth *Authorizer) (place taskPlace, refused string) {
	if !run.isolated {
		return taskPlace{tools: s.base, skills: s.opts.SkillsLoader, close: func() error { return nil }}, ""
	}
	if s.opts.WorktreeFactory == nil {
		return taskPlace{}, "worktree isolation is unavailable in this workspace (not a git repository or worktree spawner unconfigured)"
	}
	exec, dir, closePlace, err := s.opts.WorktreeFactory(ctx, run.name, auth, run.worktree)
	if err != nil {
		if run.worktree != "" {
			return taskPlace{}, fmt.Sprintf("%s cannot go on: %v; start a new task", run.name, err)
		}
		return taskPlace{}, fmt.Sprintf("create isolated git worktree failed: %v", err)
	}
	run.worktree = dir
	place = taskPlace{tools: exec, skills: s.opts.SkillsLoader, dir: dir, close: closePlace}
	if place.close == nil {
		place.close = func() error { return nil }
	}
	if se, ok := exec.(skillsExecutor); ok {
		place.skills = se.loader
	}
	return place, ""
}

// taskSetup is how a task runs: with which tools, model and steps, and the
// prefix a new one starts from.
type taskSetup struct {
	exec   ToolExecutor
	note   string
	fast   bool
	model  string
	steps  int
	prefix func() (PrefixSnapshot, error)
}

// setUpTask prepares the default task sub-agent, or the custom agent def.
func (s *SubagentExecutor) setUpTask(def *CustomAgent, place taskPlace, readOnly bool, auth *Authorizer) (setup taskSetup, refused string) {
	setup.steps = s.opts.TaskMaxSteps
	if def == nil {
		// It may explore, but not start tasks of its own.
		exec := &taskScopedExecutor{base: place.tools, parent: s, workDir: place.dir}
		setup.exec = exec
		setup.prefix = func() (PrefixSnapshot, error) {
			return s.getOrCaptureTaskSnapshot(exec, place.dir != "", place.dir, place.skills)
		}
		return setup, ""
	}
	exec := newCustomAgentExecutor(place.tools, *def, readOnly, auth)
	missing, usable := exec.missingTools()
	if !usable {
		return taskSetup{}, missing
	}
	setup.exec, setup.note = exec, missing
	setup.prefix = func() (PrefixSnapshot, error) {
		return s.getOrCaptureCustomSnapshot(*def, exec, readOnly, place.dir != "", place.dir, place.skills)
	}
	if def.MaxSteps > 0 {
		setup.steps = min(def.MaxSteps, MaxCustomAgentSteps)
	}
	switch strings.ToLower(strings.TrimSpace(def.Model)) {
	case "", "main":
	case "fast":
		setup.fast = true
	default:
		setup.model = def.Model
	}
	return setup, ""
}

func taskRefused(reason string) ToolResult {
	return ToolResult{Content: "task: " + reason, IsError: true}
}

func (s *SubagentExecutor) runTask(ctx context.Context, raw json.RawMessage) (res ToolResult, err error) {
	var args taskArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("task", err), nil
	}
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return taskRefused("prompt is required"), nil
	}
	run, def, refused := s.taskFor(args)
	if refused != "" {
		return taskRefused(refused), nil
	}
	defer func() {
		if run.session != nil {
			s.kept.put(run)
		}
	}()

	parentPlans := s.opts.ParentAuthorizer != nil && s.opts.ParentAuthorizer.Mode() == ModePlan
	readOnly := parentPlans || (def != nil && def.ReadOnly)
	if readOnly && run.isolated {
		who := "read-only task"
		if def != nil {
			who = fmt.Sprintf("read-only custom agent %q", def.Name)
		}
		return taskRefused(who + " cannot run with worktree=true"), nil
	}
	if run.name == "" {
		run.name = fmt.Sprintf("%s-%d", cmp.Or(run.agent, "task"), s.taskSeq.Add(1))
	}
	var auth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		auth = s.opts.ParentAuthorizer.NarrowChild(readOnly, nil)
	}

	place, refused := s.openTaskPlace(ctx, run, auth)
	if refused != "" {
		return taskRefused(refused), nil
	}
	defer func() {
		switch cErr := place.close(); {
		case cErr == nil:
		case err != nil:
			err = errors.Join(err, cErr)
		default:
			res.Content += "\n[" + cErr.Error() + "]"
		}
	}()
	setup, refused := s.setUpTask(def, place, readOnly, auth)
	if refused != "" {
		return taskRefused(refused), nil
	}
	if run.session == nil {
		prefix, err := setup.prefix()
		if err != nil {
			return ToolResult{}, err
		}
		if run.session, err = NewSession(SessionOptions{PrebuiltSnapshot: &prefix}); err != nil {
			return ToolResult{}, err
		}
		prompt = fmt.Sprintf("Task (%s):\n%s", cmp.Or(strings.TrimSpace(args.Description), "subtask"), prompt)
	}

	var changed changedFiles
	loop := NewLoop(LoopOptions{
		AgentName:          run.name,
		IsSubagent:         true,
		UseFastModel:       setup.fast,
		ModelChoice:        setup.model,
		MaxSteps:           setup.steps,
		MaxTurnInputTokens: s.opts.MaxTurnInputTokens,
		Session:            run.session,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          setup.exec,
		LifecycleHooks:    s.opts.LifecycleHooks,
		ScopeContext: s.bindScope(SubagentScope{
			Name:         run.name,
			IsSubagent:   true,
			ReadOnly:     readOnly,
			Authorizer:   auth,
			OnFileChange: changed.add,
			Carry:        &run.carry,
		}),
	})
	out, err := s.runChild(ctx, loop, run.name, prompt)
	if err != nil {
		return ToolResult{}, err
	}

	res = childResult(run.name, out, fmt.Sprintf("%s (%d steps)", run.name, out.Steps))
	if place.dir != "" {
		res.Content = "[worktree: " + place.dir + "]\n" + setup.note + res.Content
	} else {
		res.Content = setup.note + res.Content
	}
	res.Content += changed.taskFooter(run.name, readOnly)
	return res, nil
}
