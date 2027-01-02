package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/llm"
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
	agent    string       // the custom agent it runs as, or ""
	tier     string       // main, strong or fast, or "" for that of the agent
	isolated bool         // it runs in a git worktree of its own
	worktree string       // where that is
	changed  changedFiles // by all its turns
	session  *Session
	carry    any // see SubagentScope.Carry
}

// keptTasks holds the finished tasks of the session, oldest first. A task
// that is running is not in it: tellRunning reaches that one.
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
	tier := strings.ToLower(strings.TrimSpace(args.Model))
	if !slices.Contains([]string{"", "main", llm.TierStrong, llm.TierFast}, tier) {
		return nil, nil, fmt.Sprintf("model %q must be main, strong or fast", ui.TermSafe(args.Model))
	}
	run = &taskRun{agent: custom, isolated: args.Worktree}
	if name != "" {
		kept, ok := s.kept.take(name)
		if !ok {
			return nil, nil, s.noSuchTask(name)
		}
		if refused = kept.goesOnAs(args); refused != "" {
			s.kept.put(kept)
			return nil, nil, refused
		}
		run = kept
	}
	if tier != "" {
		run.tier = tier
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

// goesOnAs says why args are not for the task, which has begun, or "".
func (r *taskRun) goesOnAs(args taskArgs) (refused string) {
	custom := strings.TrimSpace(args.Agent)
	if (custom != "" && custom != r.agent) || (args.Worktree && !r.isolated) {
		return fmt.Sprintf("%s goes on as the agent and in the place it started; leave agent and worktree out, or start a new task", r.name)
	}
	return ""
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

func (c *changedFiles) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(maps.Keys(c.paths))
}

// taskFooter tells the parent what the task changed, whatever its answer
// claims, and how to send it another message.
func (c *changedFiles) taskFooter(name string, readOnly bool) string {
	paths := c.list()
	changes := "changed no files with its file tools"
	switch n := len(paths); {
	case readOnly && n == 0:
		changes = "ran read-only"
	case n > maxNamedChanges:
		changes = fmt.Sprintf("changed %s and %d more files", strings.Join(paths[:maxNamedChanges], ", "), n-maxNamedChanges)
	case n > 0:
		changes = "changed " + strings.Join(paths, ", ")
	}
	return fmt.Sprintf("\n[%s %s", name, ui.TermSafe(changes)) + resumeHint(name)
}

func resumeHint(name string) string { return fmt.Sprintf("; resume %q to follow up]", name) }

// taskPlace is where a task works: the tools it uses there and the skills
// they offer.
type taskPlace struct {
	tools  ToolExecutor
	auth   *Authorizer // of the agent, with this place as its workspace
	skills func() []SkillSummary
	keeper Keeper
	dir    string // its git worktree, or "" for the workspace of the session
	note   string // what to know about it
	close  func(changed []string) error
}

// openTaskPlace opens the place of run: a new worktree, the one it had, or the
// workspace of the session.
func (s *SubagentExecutor) openTaskPlace(ctx context.Context, run *taskRun, auth *Authorizer) (place taskPlace, refused string) {
	if !run.isolated {
		return taskPlace{tools: s.base, auth: auth, skills: s.opts.SkillsLoader, keeper: s.opts.Keeper, close: func([]string) error { return nil }}, ""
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
	place = taskPlace{tools: exec, auth: auth.WithWorktreeRoot(dir), skills: s.opts.SkillsLoader, dir: dir, close: closePlace}
	if place.close == nil {
		place.close = func([]string) error { return nil }
	}
	if own, ok := exec.(worktreeExecutor); ok {
		place.skills, place.keeper, place.note = own.loader, own.keeper, own.note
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
		exec := taskScopedExecutor{place.tools}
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
	if def.MaxSteps > 0 { // that of an agent file is capped, see normalizeFrozenAgents
		setup.steps = def.MaxSteps
	}
	setup.setModel(def.Model)
	return setup, ""
}

// setModel has the model of name do the work, as ValidateAgentModel returns it.
func (t *taskSetup) setModel(name string) {
	t.fast, t.model = false, ""
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "main":
	case llm.TierFast:
		t.fast = true
	default:
		t.model = name
	}
}

func taskRefused(reason string) ToolResult {
	return ToolResult{Content: "task: " + reason, IsError: true}
}

// taskJob is one turn of a task, ready to run.
type taskJob struct {
	run         *taskRun
	def         *CustomAgent // nil for the default task sub-agent
	readOnly    bool
	auth        *Authorizer
	description string
	prompt      string
	background  bool
	// drop puts back the task that was to be resumed when the job will not run.
	drop func()
}

// newTaskJob checks args and says why there is nothing to run.
func (s *SubagentExecutor) newTaskJob(args taskArgs) (job *taskJob, refused string) {
	job = &taskJob{description: strings.TrimSpace(args.Description), prompt: strings.TrimSpace(args.Prompt), background: args.Background}
	if job.prompt == "" {
		return nil, "prompt is required"
	}
	if args.Background && !s.opts.Background {
		return nil, "tasks cannot run in the background in this session"
	}
	if job.run, job.def, refused = s.taskFor(args); refused != "" {
		return nil, refused
	}
	job.drop = func() {
		if job.run.session != nil {
			s.kept.put(job.run)
		}
	}
	if refused = s.checkTaskJob(job); refused != "" {
		job.drop()
		return nil, refused
	}
	if job.run.name == "" {
		job.run.name = fmt.Sprintf("%s-%d", cmp.Or(job.run.agent, "task"), s.taskSeq.Add(1))
	}
	if s.opts.ParentAuthorizer != nil {
		job.auth = s.opts.ParentAuthorizer.NarrowChild(job.readOnly, nil)
	}
	return job, ""
}

// checkTaskJob settles whether the job is read-only and whether it may run
// where it is to.
func (s *SubagentExecutor) checkTaskJob(job *taskJob) (refused string) {
	parentPlans := s.opts.ParentAuthorizer != nil && s.opts.ParentAuthorizer.Mode() == ModePlan
	job.readOnly = parentPlans || (job.def != nil && job.def.ReadOnly)
	switch {
	case job.readOnly && job.run.isolated:
		who := "read-only task"
		if job.def != nil {
			who = fmt.Sprintf("read-only custom agent %q", job.def.Name)
		}
		return who + " cannot run with worktree=true"
	case job.background && !job.readOnly && !job.run.isolated:
		// Its edits would mix with those of the main agent and of the user, and
		// /rewind would take them for part of another turn.
		return "a background task that may change files needs worktree=true"
	}
	return ""
}

func (s *SubagentExecutor) runTask(ctx context.Context, raw json.RawMessage) (ToolResult, error) {
	var args taskArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("task", err), nil
	}
	if res, done, err := s.tellRunning(ctx, args); done || err != nil {
		return res, err
	}
	job, refused := s.newTaskJob(args)
	if refused != "" {
		return taskRefused(refused), nil
	}
	if args.Background {
		return s.runInBackground(ctx, job), nil
	}
	place, refused := s.openTaskPlace(ctx, job.run, job.auth)
	if refused != "" {
		job.drop()
		return taskRefused(refused), nil
	}
	return s.runJob(ctx, job, place, s.opts.Hooks)
}

// ownWorktreeNote is for a task whose worktree goes when it is done.
const ownWorktreeNote = "\n\n[You work in a git worktree of your own. What git ignores in it goes with it when you are done: write results that matter where git sees them, or give them in your answer.]"

// runJob runs the turn of a task in place, which it closes, and reports its
// progress to hooks.
func (s *SubagentExecutor) runJob(ctx context.Context, job *taskJob, place taskPlace, hooks TurnHooks) (res ToolResult, err error) {
	run, prompt := job.run, job.prompt
	defer func() {
		_, before := os.Stat(place.dir)
		cErr := place.close(run.changed.list())
		if _, after := os.Stat(place.dir); before == nil && after != nil {
			res.Content = strings.Replace(res.Content, resumeHint(run.name), "; its worktree held no changes and is removed, so start a new task to follow up]", 1)
		} else {
			job.drop()
			if err != nil && !job.background && run.session != nil {
				// The turn ends here, and who goes on with it would do again what is there.
				res = ToolResult{Content: interruptedToolResult + run.changed.taskFooter(run.name, job.readOnly), IsError: true}
			}
		}
		if cErr != nil && res.Content != "" {
			res.Content += "\n[" + cErr.Error() + "]"
		}
		if cErr != nil && err != nil {
			err = errors.Join(err, cErr)
		}
	}()
	if place.dir != "" && run.session == nil {
		prompt += ownWorktreeNote + place.note
	}
	setup, refused := s.setUpTask(job.def, place, job.readOnly, job.auth)
	if refused != "" {
		return taskRefused(refused), nil
	}
	if run.tier != "" {
		setup.setModel(run.tier)
	}
	if run.session == nil {
		prefix, err := setup.prefix()
		if err != nil {
			return ToolResult{}, err
		}
		if run.session, err = NewSession(SessionOptions{PrebuiltSnapshot: &prefix}); err != nil {
			return ToolResult{}, err
		}
		prompt = fmt.Sprintf("Task (%s):\n%s", cmp.Or(job.description, "subtask"), prompt)
	}
	run.session.keeper = place.keeper // the place of a resumed task is opened anew

	parent, _ := toolEventFrom(ctx)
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
			Parent:       parent.AgentName,
			IsSubagent:   true,
			ReadOnly:     job.readOnly,
			Authorizer:   place.auth,
			OnFileChange: func(path string) { changed.add(path); run.changed.add(path) },
			Carry:        &run.carry,
		}),
	})
	out, err := s.runChild(ctx, loop, childStart{run.name, prompt, job.background}, hooks)
	if err != nil {
		return ToolResult{}, err
	}

	res = childResult(run.name, out, fmt.Sprintf("%s (%d steps)", run.name, out.Steps))
	if place.dir != "" {
		res.Content = "[worktree: " + place.dir + "]\n" + setup.note + res.Content
	} else {
		res.Content = setup.note + res.Content
	}
	res.Content += changed.taskFooter(run.name, job.readOnly)
	return res, nil
}
