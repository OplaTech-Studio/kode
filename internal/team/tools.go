package team

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// desk is where one agent of the crew uses the tools of the team.
type desk struct {
	crew *Crew
	name string
}

// tool is one of the tools of the team.
type tool struct {
	spec llm.ToolSpec
	run  func(ctx context.Context, d desk, args json.RawMessage) (string, error)
}

func newTool[T any](name, description, properties, required string, run func(ctx context.Context, d desk, args T) (string, error)) tool {
	return tool{
		spec: llm.ToolSpec{
			Name: name, Description: description,
			Parameters: json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":[` + required + `]}`),
		},
		run: func(ctx context.Context, d desk, raw json.RawMessage) (string, error) {
			var args T
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", fmt.Errorf("the arguments are not as the schema says: %w", err)
			}
			return run(ctx, d, args)
		},
	}
}

// sendMessage is team_message for whoever is at the desk.
func sendMessage(ctx context.Context, d desk, a messageArgs) (string, error) {
	kind := MsgText
	if k := MessageKind(a.Kind); k == MsgFinding || k == MsgQuestion {
		kind = k
	}
	// Not the id of the call: some servers use the same ones in every reply.
	err := d.crew.Send(ctx, Message{From: d.name, To: strings.TrimPrefix(a.To, "@"), Kind: kind, Body: a.Message, Key: rand.Text()})
	return "sent", err
}

type messageArgs struct {
	To      string `json:"to"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type taskArgs struct {
	ID int `json:"id"`
}

type reportArgs struct {
	ID    int       `json:"id"`
	State TaskState `json:"state"`
	Note  string    `json:"note"`
}

type manageArgs struct {
	ID    int             `json:"id"`
	State json.RawMessage `json:"state"`
	Note  string          `json:"note"`
	Owner *string         `json:"owner"`
}

// change is what the lead asks for. An owner of "" frees the task, but in a call that has ""
// or null for the state as well it is only filled in, as is one beside a state.
func (a manageArgs) change() (TaskChange, error) {
	out := TaskChange{Note: strings.TrimSpace(a.Note)}
	if a.State != nil {
		if err := json.Unmarshal(a.State, &out.State); err != nil {
			return out, fmt.Errorf("state: %w", err)
		}
	}
	if out.State != "" && !slices.Contains([]TaskState{TaskCancelled, TaskFailed, TaskBlocked}, out.State) {
		return out, fmt.Errorf("a task is set to cancelled, failed or blocked, not to %s; its owner or the board says the rest", out.State)
	}
	if a.Owner != nil {
		out.Owner = strings.TrimPrefix(strings.TrimSpace(*a.Owner), "@")
		out.Free = out.Owner == "" && a.State == nil
	}
	if out == (TaskChange{}) {
		return out, errors.New(`nothing to change: give a state, an owner or a note; an owner of "" without a state frees the task`)
	}
	return out, nil
}

type completeArgs struct {
	ID         int      `json:"id"`
	Evidence   []string `json:"evidence"`
	NoEvidence string   `json:"no_evidence"`
}

type createArgs struct {
	Tasks []struct {
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Owner       string   `json:"owner"`
		DependsOn   []int    `json:"depends_on"`
		Accept      []string `json:"accept"`
	} `json:"tasks"`
}

type spawnArgs struct {
	Members []spawnMember `json:"members"`
}

type spawnMember struct {
	Name  string    `json:"name"`
	Role  string    `json:"role"`
	Agent string    `json:"agent"`
	Model string    `json:"model"`
	Owns  *[]string `json:"owns"`
	Runs  bool      `json:"runs_commands"`
}

type resultArgs struct {
	Command      string `json:"command"`
	IntoCheckout bool   `json:"into_checkout"`
}

type shutdownArgs struct {
	Name string `json:"name"`
	All  bool   `json:"all"`
}

var (
	toolMessage = newTool("team_message",
		"Send a message to one member of the team, or to lead. It arrives after the current step of the other, or wakes it. Nobody else sees it. Write only what the other needs to act: every message costs a request.",
		`"to":{"type":"string"},"kind":{"type":"string","enum":["message","finding","question"],"description":"question wakes the lead at once"},"message":{"type":"string"}`,
		`"to","message"`,
		sendMessage)
	toolLeadMessage = newTool("team_message",
		"Send a message to one member of the team. It arrives after its current step, or wakes it. Nobody else sees it. Write only what it needs to act: every message costs a request.",
		`"to":{"type":"string"},"message":{"type":"string"},"owns":{"type":"array","items":{"type":"string"},"description":"Files or directories that it may change from now on too. Only this lets it: a message alone does not."}`,
		`"to","message"`,
		func(ctx context.Context, d desk, a struct {
			To, Message string
			Owns        []string
		}) (string, error) {
			to := strings.TrimPrefix(a.To, "@")
			if a.Owns = given(a.Owns); len(a.Owns) > 0 {
				if err := d.crew.grant(ctx, to, a.Owns); err != nil {
					return "", fmt.Errorf("nothing was sent: %w", err)
				}
				a.Message += "\n\n[You may change " + strings.Join(a.Owns, ", ") + " from now on too.]"
			}
			return sendMessage(ctx, d, messageArgs{To: to, Message: a.Message})
		})
	toolTaskList = newTool("task_list", "The board of the team: every task with its state, owner and what it waits for.", ``, ``,
		func(ctx context.Context, d desk, _ struct{}) (string, error) { return d.crew.Board(ctx) })
	toolTaskGet = newTool("task_get", "One task of the board with its description, conditions, evidence and notes.", `"id":{"type":"integer"}`, `"id"`,
		func(ctx context.Context, d desk, a taskArgs) (string, error) {
			t, err := d.crew.task(ctx, a.ID)
			if err != nil {
				return "", err
			}
			raw, err := json.MarshalIndent(t, "", " ")
			return string(raw), err
		})
	toolTaskClaim = newTool("task_claim", "Take a ready task that nobody owns. You get tasks by yourself too when you have nothing to do.", `"id":{"type":"integer"}`, `"id"`,
		func(ctx context.Context, d desk, a taskArgs) (string, error) {
			if err := d.crew.store.Claim(ctx, d.crew.run.ID, a.ID, d.name); err != nil {
				return "", err
			}
			t, err := d.crew.task(ctx, a.ID)
			if err == nil {
				err = d.crew.store.UpdateTask(ctx, d.crew.run.ID, a.ID, d.name, TaskChange{State: TaskInProgress})
			}
			return taskPrompt(t), err
		})
	toolTaskReport = newTool("task_update", "Say how your task goes: blocked (note what you need; the lead reads it at once), failed, or in_progress again.",
		`"id":{"type":"integer"},"state":{"type":"string","enum":["in_progress","blocked","failed"]},"note":{"type":"string"}`, `"id","state","note"`,
		func(ctx context.Context, d desk, a reportArgs) (string, error) {
			if a.State == "" {
				return "", errors.New("say how it goes: the state is blocked, failed or in_progress")
			}
			if err := d.crew.store.UpdateTask(ctx, d.crew.run.ID, a.ID, d.name, TaskChange{State: a.State, Note: a.Note}); err != nil {
				return "", err
			}
			if a.State != TaskInProgress {
				d.crew.toLead(ctx, d.name, MsgTask, fmt.Sprintf("Task %d is %s: %s", a.ID, a.State, a.Note))
				d.crew.wakeLead()
			}
			return "noted", nil
		})
	toolTaskComplete = newTool("task_complete",
		"Complete your task and hand in what you changed in your worktree. evidence is what shows that it is done: files, commands with their exit codes, findings with file and line. Only without any, say why in no_evidence.",
		`"id":{"type":"integer"},"evidence":{"type":"array","items":{"type":"string"}},"no_evidence":{"type":"string"}`, `"id"`,
		func(ctx context.Context, d desk, a completeArgs) (string, error) {
			return d.crew.complete(ctx, d.name, a)
		})

	toolSpawn = newTool("team_spawn",
		"Start members of the team. Each works on its own, beside you and the others, with a conversation that begins with its role: it knows nothing of this one, so put in what it needs. "+
			"It takes tasks from the board by itself and answers your messages.",
		`"members":{"type":"array","items":{"type":"object","properties":{`+
			`"name":{"type":"string","description":"short, lower case, such as security"},`+
			`"role":{"type":"string","description":"what it does and how, what to look at, what to leave to others"},`+
			`"agent":{"type":"string","description":"a custom agent whose instructions, tools and model it has besides"},`+
			`"model":{"type":"string","description":"strong, fast or one of the user's models; the session's main one without it"},`+
			`"owns":{"type":"array","items":{"type":"string"},"description":"the files or directories that it changes, such as [\"api/\", \"go.mod\"]: it gets a git worktree of its own for them, and can run commands there. No two members own the same. [] when it changes nothing: it only reads the user's checkout"},`+
			`"runs_commands":{"type":"boolean","description":"with owns []: it gets a worktree too, to run commands in"}`+
			`},"required":["name","role","owns"]}}`, `"members"`,
		func(ctx context.Context, d desk, a spawnArgs) (string, error) { return d.crew.spawnAll(ctx, a) })
	toolCreate = newTool("task_create",
		"Put tasks on the board. Each should be worth handing out and end with something to check. They are numbered in this order after the last one there; depends_on takes such numbers. A task whose dependencies are completed is ready and is taken by its owner, or by any member that has nothing to do.",
		`"tasks":{"type":"array","items":{"type":"object","properties":{"title":{"type":"string"},"description":{"type":"string"},"owner":{"type":"string","description":"a member that you have started already; leave it out for anybody"},`+
			`"depends_on":{"type":"array","items":{"type":"integer"}},"accept":{"type":"array","items":{"type":"string"},"description":"when it counts as done"}},"required":["title","description"]}}`, `"tasks"`,
		func(ctx context.Context, d desk, a createArgs) (string, error) { return d.crew.createAll(ctx, a) })
	toolTaskManage = newTool("task_update", "Change a task: hand it to another owner (\"\" frees it for anybody), or set it to cancelled, failed or blocked. A note says why.",
		`"id":{"type":"integer"},"state":{"type":"string","enum":["cancelled","failed","blocked"]},"owner":{"type":"string"},"note":{"type":"string"}`, `"id"`,
		func(ctx context.Context, d desk, a manageArgs) (string, error) {
			change, err := a.change()
			if err == nil {
				err = d.crew.store.UpdateTask(ctx, d.crew.run.ID, a.ID, Lead, change)
			}
			if err != nil {
				return "", err
			}
			d.crew.boardChanged()
			t, err := d.crew.task(ctx, a.ID)
			return fmt.Sprintf("task %d is %s now; its owner is %s", t.ID, t.State, orNobody(t.Owner)) + d.crew.neverBegin(ctx, t), err
		})
	toolStatus = newTool("team_status", "The members with what they do and what they used, and the board. You need not ask while they work: their mail comes to you by itself.", ``, ``,
		func(ctx context.Context, d desk, _ struct{}) (string, error) { return d.crew.Status(ctx) })
	toolResult = newTool("team_result", "What the members have handed in with their completed tasks, all of it together. Your own checkout does not have it. Without a command you get the changed files and their diff. A command, such as the one that runs the tests, runs on it in a sandbox, at the root of a copy of the repository. It is gone once the team has ended, so check before that.",
		`"command":{"type":"string"},"into_checkout":{"type":"boolean","description":"puts all of it into the user's checkout, not committed, once you have checked it"}`, ``,
		func(ctx context.Context, d desk, a resultArgs) (string, error) {
			if a.IntoCheckout {
				return d.crew.host.Deliver(ctx)
			}
			return d.crew.host.Result(ctx, strings.TrimSpace(a.Command))
		})
	toolShutdown = newTool("team_shutdown", "End one member, or without a name the whole team for good once all is done or the user wants it. What was handed in stays. To change a member, end it by its name and start it again.",
		`"name":{"type":"string"},"all":{"type":"boolean","description":"end the team although tasks are open"}`, ``,
		func(ctx context.Context, d desk, a shutdownArgs) (string, error) {
			return d.crew.shutdown(ctx, a.Name, a.All)
		})
)

var (
	leadToolset   = []tool{toolSpawn, toolLeadMessage, toolStatus, toolResult, toolShutdown, toolCreate, toolTaskList, toolTaskGet, toolTaskManage, toolTaskComplete}
	memberToolset = []tool{toolMessage, toolTaskList, toolTaskGet, toolTaskClaim, toolTaskReport, toolTaskComplete}
)

func specsOf(set []tool, base []llm.ToolSpec) []llm.ToolSpec {
	out := append([]llm.ToolSpec(nil), base...)
	for _, t := range set {
		out = append(out, t.spec)
	}
	return out
}

func toolCalled(set []tool, name string) (tool, bool) {
	for _, t := range set {
		if t.spec.Name == name {
			return t, true
		}
	}
	return tool{}, false
}

// reads reports whether the tool only looks at the team. The lead may do that
// after the end too, to say what came of it.
func (t tool) reads() bool {
	return slices.Contains([]string{"team_status", "task_list", "task_get"}, t.spec.Name)
}

// use runs a tool of the team for the agent at d.
func (d desk) use(ctx context.Context, t tool, args json.RawMessage) (agent.ToolResult, error) {
	var text string
	err := errEnded
	if t.reads() || !d.crew.Ended() {
		text, err = t.run(ctx, d, args)
	}
	if err != nil {
		if ctx.Err() != nil {
			return agent.ToolResult{}, ctx.Err()
		}
		return agent.ToolResult{Content: err.Error(), Summary: ui.ClipOneLine(err.Error(), 120), IsError: true}, nil
	}
	return agent.ToolResult{Content: text, Summary: d.said(ctx, t.spec.Name, args, text)}, nil
}

// Label is a call to a tool of the team in one line, for a conversation that is
// shown again; ok is false for any other tool.
func Label(name string, args json.RawMessage) (label string, ok bool) {
	if _, ok := toolCalled(leadToolset, name); !ok {
		return "", false
	}
	return labelOf(name, args), true
}

// labelOf is a call in one line, such as "team_message: security".
func labelOf(name string, args json.RawMessage) string {
	var a struct {
		To, Name string
		Command  string
		ID       int
		Tasks    []struct{ Title string }
		Members  []struct{ Name string }
	}
	_ = json.Unmarshal(args, &a)
	about := []string{}
	for _, m := range a.Members {
		about = append(about, m.Name)
	}
	for _, t := range a.Tasks {
		about = append(about, t.Title)
	}
	if one := a.To + a.Name + a.Command; one != "" {
		about = append(about, one)
	}
	if name == "team_shutdown" && len(about) == 0 {
		about = append(about, "the team")
	}
	if a.ID > 0 {
		about = append(about, fmt.Sprintf("task %d", a.ID))
	}
	return strings.TrimSuffix(name+": "+ui.ClipOneLine(strings.Join(about, ", "), 80), ": ")
}

// memberTools adds the tools of a member to those it works with.
type memberTools struct {
	agent.ToolExecutor
	desk desk
}

func (m *memberTools) Specs() []llm.ToolSpec { return specsOf(memberToolset, m.ToolExecutor.Specs()) }

// Risk keeps the calls to the board in the order the model made them.
func (m *memberTools) Risk(name string, args json.RawMessage) (agent.ToolRisk, string) {
	if _, ok := toolCalled(memberToolset, name); ok {
		return agent.ToolRiskEditFile, labelOf(name, args)
	}
	return m.ToolExecutor.Risk(name, args)
}

func (m *memberTools) Execute(ctx context.Context, name string, args json.RawMessage) (agent.ToolResult, error) {
	if t, ok := toolCalled(memberToolset, name); ok {
		return m.desk.use(ctx, t, args)
	}
	return m.ToolExecutor.Execute(ctx, name, args)
}

// LeadTools adds the tools of the lead to those of a session while crew returns
// one; without a crew they are neither offered nor there.
type LeadTools struct {
	agent.ToolExecutor
	Crew func() *Crew
}

// DeferredSpecs passes on what the wrapped executor defers.
func (l *LeadTools) DeferredSpecs() []llm.ToolSpec {
	if d, ok := l.ToolExecutor.(interface{ DeferredSpecs() []llm.ToolSpec }); ok {
		return d.DeferredSpecs()
	}
	return nil
}

// Specs lists the tools of the session and, with a crew, of its lead.
func (l *LeadTools) Specs() []llm.ToolSpec {
	if l.Crew() == nil {
		return l.ToolExecutor.Specs()
	}
	return specsOf(leadToolset, l.ToolExecutor.Specs())
}

// Risk keeps the calls to the team in the order the model made them.
func (l *LeadTools) Risk(name string, args json.RawMessage) (agent.ToolRisk, string) {
	if _, ok := toolCalled(leadToolset, name); ok && l.Crew() != nil {
		return agent.ToolRiskEditFile, labelOf(name, args)
	}
	return l.ToolExecutor.Risk(name, args)
}

// Execute runs a tool of the lead or of the session.
func (l *LeadTools) Execute(ctx context.Context, name string, args json.RawMessage) (agent.ToolResult, error) {
	if t, ok := toolCalled(leadToolset, name); ok {
		if crew := l.Crew(); crew != nil {
			return desk{crew, Lead}.use(ctx, t, args)
		}
		return agent.ToolResult{Content: "there is no team; the user starts one with /swarm", IsError: true}, nil
	}
	return l.ToolExecutor.Execute(ctx, name, args)
}

func (c *Crew) task(ctx context.Context, id int) (Task, error) {
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	if err != nil {
		return Task{}, err
	}
	for _, t := range tasks {
		if t.ID == id {
			return t, nil
		}
	}
	return Task{}, fmt.Errorf("no task %d: %w", id, ErrNotFound)
}

// neverBegin says which tasks wait for t, which is cancelled or failed, or returns "". Nobody
// would take them up, and the team stood still without a word.
func (c *Crew) neverBegin(ctx context.Context, t Task) string {
	if t.State != TaskCancelled && t.State != TaskFailed {
		return ""
	}
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	c.keep(err)
	var wait []string
	for _, other := range tasks {
		if other.State == TaskPending && slices.Contains(other.DependsOn, t.ID) {
			wait = append(wait, fmt.Sprint(other.ID))
		}
	}
	if len(wait) == 0 {
		return ""
	}
	return fmt.Sprintf(". Nobody can begin %s, which waits for it: cancel that too, and create it anew without depends_on %d if it is still to be done", strings.Join(wait, ", "), t.ID)
}

func (c *Crew) boardChanged() {
	c.wakeAll()
	c.host.Changed()
}

// complete hands in the work of the task's owner before the task counts as
// done, so that those who wait for it find it.
func (c *Crew) complete(ctx context.Context, by string, a completeArgs) (string, error) {
	t, err := c.task(ctx, a.ID)
	if err == nil {
		err = mayComplete(t, by) // before anything of it gets into the result
	}
	if err != nil {
		return "", err
	}
	var files []string
	if by != Lead && t.Owner == by {
		m, err := c.member(by)
		if err != nil {
			return "", err
		}
		if files, err = c.host.HandIn(ctx, m); err != nil {
			return "", fmt.Errorf("nothing was handed in and the task is still yours: %w", err)
		}
	}
	if len(files) > 0 {
		a.Evidence = append(a.Evidence, "changed "+strings.Join(files, ", "))
	}
	// A member that is stopped now has handed in all the same.
	if err := c.store.CompleteTask(context.WithoutCancel(ctx), c.run.ID, a.ID, by, a.Evidence, a.NoEvidence); err != nil {
		return "", err
	}
	c.boardChanged()
	if len(files) > 0 {
		return fmt.Sprintf("task %d is completed; handed in %s", a.ID, strings.Join(files, ", ")), nil
	}
	return fmt.Sprintf("task %d is completed", a.ID), nil
}

// pausedNote goes with what the lead gives to a team that waits.
const pausedNote = "But the team is paused, so nobody works before the user lets it go on with /swarm resume. Tell them that and end your turn; do not wait for the members."

func (c *Crew) spawnAll(ctx context.Context, a spawnArgs) (string, error) {
	var started, readers []string
	for _, m := range a.Members { // left out by mistake it made members that could change nothing
		if m.Owns == nil {
			return "", fmt.Errorf("nobody was started, as owns of %s is missing: say which files or directories it changes, or [] when it only reads", m.Name)
		}
	}
	note, missing := "", ""
	if slices.ContainsFunc(a.Members, func(m spawnMember) bool { return m.Runs || len(given(*m.Owns)) > 0 }) {
		missing = c.host.Missing(ctx) // once one has started it is too late to ask
	}
	for _, m := range a.Members {
		spec := MemberSpec{Role: m.Role, Agent: m.Agent, Model: m.Model, Transcript: c.run.ID + "-" + m.Name}
		if owns := given(*m.Owns); len(owns) > 0 || m.Runs {
			spec.Worktree, spec.Owns = true, owns
		}
		name := strings.TrimPrefix(m.Name, "@")
		if err := c.Spawn(ctx, name, spec); err != nil {
			return "", errors.Join(fmt.Errorf("%s was not started: %w", name, err), startedNote(started))
		}
		if started = append(started, name); !spec.Worktree {
			readers = append(readers, name)
		} else if missing != "" {
			note, missing = " Their worktrees begin at the last commit, without what is not committed in the checkout: "+missing+
				". They do not see that, and what they change in those files will not fit the checkout. If their work needs it, end them and tell the user to commit it first.", ""
		}
	}
	if len(started) == 0 {
		return "", errors.New("name at least one member")
	}
	if len(readers) > 0 {
		said := " They own nothing and can change no file."
		if len(readers) < len(started) {
			said = " These own nothing and can change no file: " + strings.Join(readers, ", ") + "."
		}
		note = said + " If one has to, end it by its name and start it again with owns." + note
	}
	how := " They take ready tasks from the board now; end your turn when you have nothing else to do, and their mail wakes you."
	if c.Paused() {
		how = " " + pausedNote
	}
	return "started " + strings.Join(started, ", ") + "." + note + how, nil
}

func startedNote(started []string) error {
	if len(started) == 0 {
		return nil
	}
	return fmt.Errorf("started before it: %s", strings.Join(started, ", "))
}

func (c *Crew) createAll(ctx context.Context, a createArgs) (string, error) {
	if len(a.Tasks) == 0 {
		return "", errors.New("name at least one task")
	}
	var ids []string
	for _, t := range a.Tasks {
		id, err := c.store.CreateTask(ctx, c.run.ID, Lead, NewTask{
			Title: t.Title, Description: t.Description, Owner: strings.TrimPrefix(t.Owner, "@"), DependsOn: t.DependsOn, Accept: t.Accept,
		})
		if err != nil {
			c.boardChanged()
			return "", fmt.Errorf("%q and those after it were not created: %w (created: %s)", t.Title, err, strings.Join(ids, ", "))
		}
		ids = append(ids, fmt.Sprint(id))
	}
	c.boardChanged()
	made := "created tasks " + strings.Join(ids, ", ")
	if c.Paused() {
		made += ". " + pausedNote
	}
	return made, nil
}

// unfinished says why the lead can hardly mean to end the team, or returns "".
func (c *Crew) unfinished(ctx context.Context) (string, error) {
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	if err != nil {
		return "", err
	}
	open := 0
	for _, t := range tasks {
		if !t.State.Over() {
			open++
		}
	}
	switch {
	case len(tasks) == 0:
		return "it has had no task yet", nil
	case open > 0:
		return fmt.Sprintf("%d of its tasks are open", open), nil
	}
	return "", nil
}

func (c *Crew) anyDone(ctx context.Context) (bool, error) {
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	return slices.ContainsFunc(tasks, func(t Task) bool { return t.State == TaskCompleted }), err
}

// allEnded begins what the lead hears when its members are gone and the team is not.
const allEnded = "every member has ended."

func (c *Crew) shutdown(ctx context.Context, name string, all bool) (string, error) {
	if name = strings.TrimPrefix(name, "@"); name != "" {
		if !c.stop(name, byLead) {
			return "", fmt.Errorf("%s is not at work", name)
		}
		return name + " ends after its current step", nil
	}
	if why, err := c.unfinished(ctx); err != nil || why != "" && !all {
		return "", cmp.Or(err, fmt.Errorf("the team was not ended: %s. Only the user can start another. To change a member, end it by its name and start it again with team_spawn. To end the team all the same, set all", why))
	}
	// Often it only wants to start them another way, and it could not start a team again.
	if done, err := c.anyDone(ctx); err != nil || !done && c.stopAll() {
		return allEnded + " No task was completed yet, so the team is still there: start its members again with team_spawn. To end it for good, call this once more", err
	}
	result, err := c.End(ctx, byLead)
	if err != nil {
		return "", err
	}
	if strings.Contains(result, " /worktrees ") {
		result += ". The commands are for the user: neither you nor your commands can open that worktree any more"
	}
	return strings.TrimSpace("the team has ended. " + result), nil
}
