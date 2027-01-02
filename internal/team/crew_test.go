package team_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// crewRig is a crew whose members talk to a fake model: play answers for the
// member called name, given the conversation so far.
type crewRig struct {
	t    *testing.T
	path string
	play func(name string, conversation []llm.Message) (llm.Message, error)

	crew  *team.Crew
	store *team.Store
	end   context.CancelFunc

	mu       sync.Mutex
	requests map[string]int
	saved    map[string][]llm.Message
	said     []string
	handIn   func(m team.Member) ([]string, error)
	open     func(name string) error                      // refuses to start a member
	settle   error                                        // what a member that starts has to know
	catchUp  func(ctx context.Context, name string) error // runs before its next piece of work, and between steps
	came     map[string][]string                          // what others have handed in, by who gets it next
	left     []string
	owns     []string // what the host was told of who may change what
	overs    int      // how often the team was put away
	wake     chan struct{}
	checking func() // while a member is looked at that is to start
	missing  string // what the worktrees of the members do not have
	refuses  error  // why no member can be started
}

func newCrewRig(t *testing.T, limits team.Limits, play func(name string, conversation []llm.Message) (llm.Message, error)) *crewRig {
	t.Helper()
	r := &crewRig{t: t, path: filepath.Join(t.TempDir(), "state.db"), play: play, requests: map[string]int{}, saved: map[string][]llm.Message{}, wake: make(chan struct{}, 1)}
	r.store = board(t, r.path)
	must(t, r.store.CreateRun(t.Context(), team.Run{ID: runID, SessionID: "s1", Kind: "swarm", Goal: "review", Limits: limits}))
	r.start()
	return r
}

// start opens the crew as a process that begins does.
func (r *crewRig) start() {
	r.t.Helper()
	ctx, end := context.WithCancel(context.Background())
	run, err := r.store.LatestRun(ctx, "s1")
	must(r.t, err)
	r.crew, err = team.NewCrew(ctx, r.store, r, run)
	must(r.t, err)
	crew := r.crew
	r.end = func() {
		end()
		wait, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := crew.Wait(wait); err != nil {
			r.t.Errorf("the crew did not end: %v", err)
		}
	}
	r.t.Cleanup(r.end)
}

type noTools struct{}

func (noTools) Specs() []llm.ToolSpec { return nil }
func (noTools) Risk(name string, _ json.RawMessage) (agent.ToolRisk, string) {
	return agent.ToolRiskReadOnly, name
}
func (noTools) Execute(_ context.Context, name string, _ json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "no tool " + name, IsError: true}, nil
}

// StreamChat is the model. The system message names the member.
func (r *crewRig) StreamChat(ctx context.Context, req llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	_, name, _ := strings.Cut(req.Messages[0].Content, `<custom_agent_instructions name="`)
	name, _, _ = strings.Cut(name, `"`)
	r.mu.Lock()
	r.requests[name]++
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}
	msg, err := r.play(name, req.Messages[1:])
	msg.Role = llm.RoleAssistant
	return llm.ChatResponse{Message: msg, HasUsage: true, Usage: llm.TokenUsage{InputTokens: 100, OutputTokens: 10}}, cmp.Or(err, ctx.Err())
}

func (r *crewRig) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

type oneModel struct{ client llm.Client }

func (m oneModel) Main() (llm.Client, config.ModelSpec, error) {
	return m.client, config.ModelSpec{Model: "m", ContextWindow: 100_000, Pricing: config.ModelPricing{InputPer1M: 1000, OutputPer1M: 1000}}, nil
}
func (m oneModel) Fast() (llm.Client, config.ModelSpec, error)    { return m.Main() }
func (m oneModel) Compact() (llm.Client, config.ModelSpec, error) { return m.Main() }
func (oneModel) RecordUsage(config.ModelSpec, llm.TokenUsage)     {}

func (r *crewRig) Open(ctx context.Context, m team.Member, tools func(agent.ToolExecutor) agent.ToolExecutor, onUsage func(llm.TokenUsage, float64)) (*agent.Member, error) {
	exec := agent.NewExecutorWithSubagents(noTools{}, agent.SubagentOptions{Router: oneModel{r}, WorktreeRoot: filepath.Dir(r.path)})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open != nil {
		if err := r.open(m.Name); err != nil {
			return nil, err
		}
	}
	am, err := exec.OpenMember(ctx, agent.MemberSpec{
		Name: m.Name, Def: agent.CustomAgent{Name: m.Name, Body: m.Spec.Role}, Tools: tools, History: r.saved[m.Name], OnUsage: onUsage,
	})
	return am, cmp.Or(err, r.settle)
}

func (r *crewRig) Save(_ context.Context, m team.Member, am *agent.Member) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved[m.Name] = am.History()
	return nil
}

func (r *crewRig) HandIn(_ context.Context, m team.Member) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handIn == nil {
		return nil, nil
	}
	return r.handIn(m)
}

func (r *crewRig) CatchUp(ctx context.Context, m team.Member) ([]string, error) {
	r.mu.Lock()
	catchUp, came := r.catchUp, r.came[m.Name]
	delete(r.came, m.Name)
	r.mu.Unlock()
	if catchUp == nil {
		return came, nil
	}
	return came, catchUp(ctx, m.Name)
}

func (r *crewRig) Leave(_ context.Context, m team.Member, _ *agent.Member, over bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if over {
		r.left = append(r.left, m.Name)
	}
	return nil
}

func (r *crewRig) Say(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = append(r.said, text)
}
func (r *crewRig) Joined(string) {}
func (r *crewRig) Owns(name string, paths []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owns = append(r.owns, name+": "+strings.Join(paths, " "))
}
func (r *crewRig) Changed()                       {}
func (r *crewRig) Missing(context.Context) string { return r.missing }
func (r *crewRig) Check(context.Context, team.MemberSpec) error {
	if r.checking != nil {
		r.checking()
	}
	return r.refuses
}
func (r *crewRig) Result(_ context.Context, command string) (string, error) {
	return "handed in, after " + command, nil
}

func (r *crewRig) Deliver(context.Context) (string, error) { return "in the checkout now", nil }

func (r *crewRig) Over(context.Context) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overs++
	return "the result"
}
func (r *crewRig) WakeLead() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *crewRig) asked(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[name]
}

func (r *crewRig) spawn(names ...string) {
	r.t.Helper()
	for _, name := range names {
		must(r.t, r.crew.Spawn(r.t.Context(), name, team.MemberSpec{Role: "role of " + name}))
	}
}

// waitLead waits until the lead is woken and returns its mail.
func (r *crewRig) waitLead() string {
	r.t.Helper()
	select {
	case <-r.wake:
	case <-time.After(10 * time.Second):
		status, _ := r.crew.Status(context.Background())
		r.t.Fatalf("the lead was not woken; the team is at\n%s", status)
	}
	mail, err := r.crew.LeadMail(r.t.Context(), 0)
	must(r.t, err)
	var letters []string
	for _, m := range mail {
		letters = append(letters, team.Letter(m))
		must(r.t, r.crew.LeadRead(r.t.Context(), m.ID))
	}
	return strings.Join(letters, "\n")
}

func (r *crewRig) waitFor(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			status, _ := r.crew.Status(context.Background())
			r.t.Fatalf("no %s; the team is at\n%s", what, status)
		}
	}
}

func say(text string) (llm.Message, error) { return llm.Message{Content: text}, nil }

func call(name string, args any) (llm.Message, error) {
	raw, _ := json.Marshal(args)
	return llm.Message{ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("c%d", time.Now().UnixNano()), Name: name, Arguments: string(raw)}}}, nil
}

type obj = map[string]any

// dutiful is a member that completes the task it is given and says so.
func dutiful(name string, conversation []llm.Message) (llm.Message, error) {
	last := conversation[len(conversation)-1]
	if last.Role == llm.RoleTool {
		return say(name + " is done: " + last.Content)
	}
	var id int
	if _, after, ok := strings.Cut(last.Content, "Task "); ok {
		_, _ = fmt.Sscanf(after, "%d", &id)
	}
	if id == 0 {
		return say(name + " heard: " + last.Content)
	}
	return call("task_complete", obj{"id": id, "evidence": []string{"go test ./... exit 0"}})
}

// What others hand in is there for a member in the middle of its work, which is told
// once: it wrote a stand-in for a part that was long done.
func TestWhatOthersHandInComesToAMemberAtWork(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, nil)
	var files []string
	for i := range 14 {
		files = append(files, fmt.Sprintf("api/%02d.go", i))
	}
	step := 0
	r.play = func(string, []llm.Message) (llm.Message, error) {
		if step++; step == 2 {
			r.mu.Lock()
			r.came = map[string][]string{"a": files}
			r.mu.Unlock()
		}
		if step < 5 {
			return call("task_list", obj{})
		}
		return say("done")
	}
	r.spawn("a")
	r.crew.Tell("a", "make the pages")
	r.atRest("a", 5)
	if got := strings.Count(r.read("a"), "it is in your worktree now: api/00.go, "); got != 1 || !strings.Contains(r.read("a"), "api/11.go and 2 more. Work with it") {
		t.Errorf("told %d times:\n%s", got, r.read("a"))
	}
}

func TestMembersWorkOffTheBoardAndWakeTheLeadOnce(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, dutiful)
	r.handIn = func(m team.Member) ([]string, error) { return []string{m.Name + ".go"}, nil }
	addTask(t, r.store, team.NewTask{Title: "schema", Owner: ""})
	addTask(t, r.store, team.NewTask{Title: "handler", DependsOn: []int{1}})
	addTask(t, r.store, team.NewTask{Title: "docs", DependsOn: []int{1}})
	r.spawn("a", "b")
	mail := r.waitLead()
	for _, id := range []string{"task 1", "task 2", "task 3"} {
		if !strings.Contains(mail, "worked on "+id) {
			t.Errorf("the lead does not hear of %s:\n%s", id, mail)
		}
	}
	tasks, err := r.store.Tasks(t.Context(), runID)
	must(t, err)
	for _, task := range tasks {
		if task.State != team.TaskCompleted || !slices.Contains(task.Evidence, "changed "+task.Owner+".go") {
			t.Errorf("task %+v", task)
		}
	}
	if n := r.crew.Working(); n != 0 {
		t.Errorf("%d members still work", n)
	}
	used, err := r.store.Used(t.Context(), runID)
	must(t, err)
	if requests := r.asked("a") + r.asked("b"); used.InputTokens != 100*requests || used.CostUSD <= 0 || requests != 6 {
		t.Errorf("used %+v for %d requests", used, requests)
	}
	if mail, err := r.crew.LeadMail(t.Context(), 0); err != nil || len(mail) > 0 {
		t.Errorf("there is more mail: %+v, %v", mail, err)
	}
}

func TestAMemberWritesToAnother(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		last := conversation[len(conversation)-1]
		if name == "a" && len(conversation) == 1 {
			return call("team_message", obj{"to": "@b", "kind": "finding", "message": "the token is never checked"})
		}
		return say(name + " heard: " + last.Content)
	})
	r.spawn("b")
	r.waitFor("rest", func() bool { return r.crew.Working() == 0 })
	if n := r.asked("b"); n != 0 {
		t.Errorf("b made %d requests with nothing to do", n)
	}
	r.spawn("a")
	if !r.crew.Tell("a", "tell b what you found") {
		t.Fatal("a cannot be told anything")
	}
	mail := r.waitLead()
	if !strings.Contains(mail, "b heard: ") || !strings.Contains(mail, "the token is never checked") || !strings.Contains(mail, "from a (finding)") {
		t.Errorf("the lead gets\n%s", mail)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if got := strings.Count(fmt.Sprint(r.saved["b"]), "the token is never checked"); got != 2 { // the message and its echo
		t.Errorf("b read it %d times", got-1)
	}
	if strings.Contains(fmt.Sprint(r.saved["b"]), "tell b what you found") {
		t.Error("b got what the user told a")
	}
}

// A member asks for a file that is not its own. The lead said yes and it was
// refused all the same, since its paths were settled when it was started.
func TestTheLeadGivesAMemberMoreToChange(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		return say(name + " heard: " + conversation[len(conversation)-1].Content)
	})
	must(t, r.crew.Spawn(t.Context(), "writer", team.MemberSpec{Role: "write", Worktree: true, Owns: []string{"view.go"}}))
	must(t, r.crew.Spawn(t.Context(), "reader", team.MemberSpec{Role: "read"}))
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	send := func(args string) agent.ToolResult {
		t.Helper()
		res, err := lead.Execute(t.Context(), "team_message", []byte(args))
		must(t, err)
		return res
	}
	if res := send(`{"to":"writer","message":"yes, draw.go too","owns":["draw.go","draw/"]}`); res.IsError {
		t.Fatalf("not sent: %s", res.Content)
	}
	if mail := r.waitLead(); !strings.Contains(mail, "[You may change draw.go, draw/ from now on too.]") {
		t.Errorf("the member hears\n%s", mail)
	}
	if res := send(`{"to":"reader","message":"you too","owns":["draw.go"]}`); !res.IsError || !strings.Contains(res.Content, "nothing was sent: reader only reads") {
		t.Errorf("one without a worktree: %+v", res)
	}
	members, err := r.store.Members(t.Context(), runID)
	must(t, err)
	for _, m := range members {
		if m.Name == "writer" && !slices.Equal(m.Spec.Owns, []string{"view.go", "draw.go", "draw/"}) {
			t.Errorf("after a restart it may change %q", m.Spec.Owns)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.owns, []string{"writer: view.go draw.go draw/"}) {
		t.Errorf("the host was told %q", r.owns)
	}
}

func TestAQuestionWakesTheLeadWhileOthersWork(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		if name == "slow" {
			<-release
		}
		if name == "asks" && len(conversation) == 1 {
			return call("team_message", obj{"to": "lead", "kind": "question", "message": "which port?"})
		}
		return say("fine")
	})
	r.spawn("slow", "asks")
	r.crew.Tell("slow", "go")
	r.waitFor("request", func() bool { return r.asked("slow") == 1 })
	r.crew.Tell("asks", "go")
	if mail := r.waitLead(); !strings.Contains(mail, "which port?") {
		t.Errorf("the lead gets\n%s", mail)
	}
	if r.crew.Working() == 0 {
		t.Error("slow does not work any more")
	}
	close(release)
	r.waitLead()
}

func TestStoppingAMemberLeavesItsTaskToTheOthers(t *testing.T) {
	t.Parallel()
	stuck := make(chan struct{})
	var once sync.Once
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		if name == "a" && len(conversation) == 1 {
			once.Do(func() { close(stuck) })
			time.Sleep(20 * time.Millisecond)
		}
		if last := conversation[len(conversation)-1].Content; strings.Contains(last, "You had ended") {
			return say(name + " heard: " + last[strings.LastIndex(last, "]")+1:])
		}
		return dutiful(name, conversation)
	})
	addTask(t, r.store, team.NewTask{Title: "one", Owner: ""})
	r.spawn("a")
	<-stuck
	if !r.crew.Stop("a") || r.crew.Stop("nobody") {
		t.Error("a was not the one to stop")
	}
	r.spawn("b")
	r.waitFor("end of task 1", func() bool { return states(t, r.store) == "1:completed/b" })
	members, err := r.store.Members(t.Context(), runID)
	must(t, err)
	if members[0].State != team.MemberStopped || !strings.Contains(members[0].Detail, "stopped by the user") {
		t.Errorf("a = %+v", members[0])
	}
	// A message starts it again with what it knows.
	if !r.crew.Tell("a", "are you there?") {
		t.Fatal("a is gone for good")
	}
	r.waitFor("answer", func() bool { return strings.HasSuffix(r.read("a"), "are you there?") })
}

func TestAMemberThatLeavesItsTaskOpenIsRemindedOnce(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(string, []llm.Message) (llm.Message, error) { return say("I think it is fine") })
	addTask(t, r.store, team.NewTask{Title: "one"})
	r.spawn("a")
	mail := r.waitLead()
	if got := states(t, r.store); got != "1:blocked/a" || r.asked("a") != 2 || !strings.Contains(mail, "I think it is fine") {
		t.Errorf("board %q after %d requests; the lead gets\n%s", got, r.asked("a"), mail)
	}
}

func TestATeamPausesAtItsLimit(t *testing.T) {
	t.Parallel()
	var finish atomic.Bool
	r := newCrewRig(t, team.Limits{InputTokens: 300}, func(name string, conversation []llm.Message) (llm.Message, error) {
		if finish.Load() {
			return dutiful(name, conversation)
		}
		return call("task_list", obj{}) // on and on
	})
	addTask(t, r.store, team.NewTask{Title: "one"})
	r.spawn("a", "b")
	r.waitFor("pause", func() bool { return r.crew.Limited() && r.crew.Size() == 0 })
	total := r.asked("a") + r.asked("b")
	if total > 5 { // three, and what ran beside the last one
		t.Errorf("%d requests with a limit of three", total)
	}
	if said := r.notices(); !strings.Contains(said, "the team pauses: the team sent 3") || !strings.Contains(said, "of 300 input tokens") {
		t.Errorf("the user is told %q", said)
	}
	owner := states(t, r.store)
	if owner != "1:in_progress/a" && owner != "1:in_progress/b" {
		t.Errorf("the board is %q: the task has to stay with who is at it", owner)
	}
	run, err := r.store.LatestRun(t.Context(), "s1")
	must(t, err)
	if run.State != team.RunActive {
		t.Errorf("the run is %s", run.State)
	}
	if r.crew.Tell("a", "go on") || r.crew.Spawn(t.Context(), "c", team.MemberSpec{Role: "more"}) == nil {
		t.Error("a paused team takes work")
	}
	r.crew.Resume() // with the same limit
	time.Sleep(30 * time.Millisecond)
	if now := r.asked("a") + r.asked("b"); now != total {
		t.Errorf("%d more requests after the limit", now-total)
	}

	r.end()
	finish.Store(true)
	must(t, r.store.SetLimits(t.Context(), runID, team.Limits{InputTokens: 100000}))
	r.start()
	r.crew.Resume()
	want := strings.Replace(owner, "in_progress", "completed", 1)
	r.waitFor("end of the task with a higher limit", func() bool { return states(t, r.store) == want })
}

func TestTheLeadIsToldBeforeTheLimit(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{InputTokens: 1000}, func(name string, conversation []llm.Message) (llm.Message, error) {
		return call("task_list", obj{})
	})
	addTask(t, r.store, team.NewTask{Title: "one"})
	r.spawn("a")
	var from []string
	r.waitFor("the word that it is paused", func() bool {
		mail, err := r.crew.LeadMail(t.Context(), 0)
		must(t, err)
		from = nil
		for _, m := range mail {
			if m.From == "kode" {
				from = append(from, m.Body)
			}
		}
		return len(from) > 0 && strings.Contains(from[len(from)-1], "The team is paused")
	})
	if len(from) != 2 || !strings.Contains(from[0], "A limit is near: the team sent 800 of 1000") && !strings.Contains(from[0], "A limit is near: the team sent 750 of 1000") || !strings.Contains(from[1], "The team is paused") {
		t.Errorf("the lead gets %q", from)
	}
}

// Nor does it give up: once its provider answers, it goes on with the task that it had.
func TestAFailedMemberDoesNotTakeTheOthersDown(t *testing.T) {
	t.Parallel()
	var back atomic.Bool
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		if name == "bad" && !back.Load() {
			return llm.Message{}, fmt.Errorf("the provider of bad: %w", llm.ErrNoAPIKey)
		}
		return dutiful(name, conversation)
	})
	addTask(t, r.store, team.NewTask{Title: "one"})
	r.spawn("bad")
	if mail := r.waitLead(); !strings.Contains(mail, "the provider of bad: API key is missing. It keeps its task") {
		t.Errorf("the lead gets\n%s", mail)
	}
	r.waitFor("word when it goes on", func() bool {
		members, err := r.store.Members(t.Context(), runID)
		must(t, err)
		return strings.HasPrefix(members[0].Detail, "it tries again by itself at ") && r.crew.Working() == 1 && strings.Contains(r.notices(), "bad: the provider of bad")
	})
	addTask(t, r.store, team.NewTask{Title: "two"})
	r.spawn("good")
	r.waitFor("end of the other task", func() bool { return states(t, r.store) == "1:in_progress/bad 2:completed/good" })
	back.Store(true)
	if !r.crew.Tell("bad", "the key is there now") { // which ends its wait
		t.Fatal("bad is gone")
	}
	r.waitFor("end of its task", func() bool { return states(t, r.store) == "1:completed/bad 2:completed/good" })
}

func TestATeamWaitsForTheUserAfterARestart(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	started := make(chan struct{}, 1)
	hang := true
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		mu.Lock()
		stuck := hang
		mu.Unlock()
		if last := conversation[len(conversation)-1]; stuck && last.Role == llm.RoleTool {
			started <- struct{}{}
			time.Sleep(30 * time.Millisecond) // kode is killed meanwhile
		} else if stuck {
			return call("task_list", obj{})
		}
		return dutiful(name, conversation)
	})
	addTask(t, r.store, team.NewTask{Title: "one"})
	r.spawn("a")
	must(t, r.store.Send(t.Context(), team.Run{ID: runID}, team.Message{From: team.Lead, To: "a", Kind: team.MsgText, Body: "mind the gap", Key: "k"}))
	<-started
	r.end()
	mu.Lock()
	hang = false
	mu.Unlock()
	before := r.asked("a")

	r.start()
	if !r.crew.Paused() {
		t.Error("the team goes on by itself")
	}
	time.Sleep(30 * time.Millisecond)
	if got := r.asked("a"); got != before {
		t.Errorf("%d requests before the user said so", got-before)
	}
	r.crew.Resume()
	r.waitFor("end of the task", func() bool { return states(t, r.store) == "1:completed/a" })
	r.waitLead()
	r.mu.Lock()
	defer r.mu.Unlock()
	if got := strings.Count(fmt.Sprint(r.saved["a"]), "mind the gap"); got != 1 {
		t.Errorf("a read the message %d times", got)
	}
}

func TestTheUserSeesWhatWasSaidAndNotTheEnvelope(t *testing.T) {
	t.Parallel()
	mine := team.Letter(team.Message{ID: 5, From: team.User, Kind: "message", Body: "look at\nthe tests"})
	other := team.Letter(team.Message{ID: 6, From: "security", Kind: "finding", Body: "a.go:3 leaks\n\na token"})
	if got, want := team.Shown(mine+"\n"+other), "look at\nthe tests\nsecurity (finding): a.go:3 leaks\n\na token"; got != want {
		t.Errorf("shown is %q, want %q", got, want)
	}
	told := team.Letter(team.Message{ID: 7, From: team.Lead, Kind: team.MsgText, Body: "look at b.go too"})
	if got := team.Shown(told); got != "lead: look at b.go too" {
		t.Errorf("shown is %q", got)
	}
	if got := team.Shown("an ordinary prompt"); got != "an ordinary prompt" {
		t.Errorf("shown is %q", got)
	}
}

// Of two members of one name that start at once, one is refused: it would take the role of the other.
func TestANameIsGivenOnce(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{Members: 3}, func(string, []llm.Message) (llm.Message, error) {
		return llm.Message{Role: llm.RoleAssistant, Content: "done"}, nil
	})
	second := make(chan struct{})
	var looked atomic.Int32
	r.checking = func() {
		if looked.Add(1) == 2 {
			close(second)
		}
		select {
		case <-second:
		case <-time.After(50 * time.Millisecond): // the other one waits its turn
		}
	}
	errs := make(chan error, 2)
	for _, role := range []string{"to write", "to read"} {
		go func() { errs <- r.crew.Spawn(t.Context(), "worker", team.MemberSpec{Role: role}) }()
	}
	if a, b := <-errs, <-errs; (a == nil) == (b == nil) {
		t.Errorf("answers: %v and %v", a, b)
	}
}
