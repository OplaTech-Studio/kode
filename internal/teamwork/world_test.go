package teamwork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// testSpec has a requirement for each of the two milestones of testPlan, and
// one that only a reviewer can check.
const testSpec = `---
goal: Build a shop
workspace: the repository shop on branch main
in_scope: [cart, checkout]
out_of_scope: [payment]
requirements:
  - {id: R1, text: The cart adds up, command: check cart}
  - {id: R2, text: The checkout works, command: check checkout}
  - {id: R3, text: The code reads well, check: names say what things are}
forbidden_paths: [solutions]
max_parallel: 2
max_repair_rounds: 2
budget: {usd: 100, tokens: 1000000, minutes: 600}
stop_conditions: [the budget is half used]
---

# Background
A shop.
`

func testPlan() planAnswer {
	return planAnswer{Milestones: []milestonePlan{
		{ID: "M1", Goal: "the cart is there", Requirements: []string{"R1"}, Commands: []string{"check cart"}},
		{ID: "M2", Goal: "the checkout is there", DependsOn: []string{"M1"}, Requirements: []string{"R2", "R3"}, Commands: []string{"check checkout"}},
	}, Decisions: []string{"cart first, the checkout needs it"}}
}

func testTask(id string, deps []string, owned ...string) taskPlan {
	return taskPlan{ID: id, Title: "do " + id, Instructions: "write " + strings.Join(owned, " and "), Owned: owned, DependsOn: deps}
}

// tick is the clock of a test. It stands still unless it is moved.
type tick struct {
	mu     sync.Mutex
	now    time.Time
	timers map[chan time.Time]time.Time
	late   bool            // no timer fires
	waited []time.Duration // the pauses before a call was tried again, which pass at once
	touch  func()
}

func (c *tick) Now() time.Time {
	c.touch()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *tick) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if !c.late && slices.Contains(retryPauses, d) {
		c.waited = append(c.waited, d)
		c.now = c.now.Add(d)
		ch <- c.now
		return ch
	}
	c.timers[ch] = c.now.Add(d)
	return ch
}

// asked waits until something sleeps for at most d, as a run does that watches
// its time, or until ctx ends.
func (c *tick) asked(ctx context.Context, d time.Duration) {
	for ctx.Err() == nil {
		c.mu.Lock()
		for _, at := range c.timers {
			if !at.After(c.now.Add(d)) {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		time.Sleep(50 * time.Microsecond)
	}
}

func (c *tick) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for ch, at := range c.timers {
		if !c.late && !at.After(c.now) {
			ch <- c.now
			delete(c.timers, ch)
		}
	}
}

// world is what outlives a process: the disk with state.db, the documents and
// the files of the run. It also plays all agents, each by the function under its
// name in on, or by what an agent of its role does when all goes well.
type world struct {
	t       *testing.T
	dir     string
	clock   *tick
	plan    planAnswer
	tasks   map[string][]taskPlan // by milestone
	command map[string]func(files map[string]string) (int, string)
	on      map[string]func(ctx context.Context, job Job) (Result, error)
	never   map[string]string // why a command can never run here
	refused map[string]string // why one is refused when it is to run

	mu       sync.Mutex
	full     error                        // why no place can be opened
	files    map[string]string            // the combined state
	snaps    map[string]map[string]string // by name
	places   map[string]map[string]string
	jobs     []Job
	ran      []string    // commands
	approved []string    // those of them that the specification has
	lines    []string    // what the user was told
	calls    int         // of anything outside of the engine
	dies     func() bool // whether the process dies at a call, nil for never
	kill     context.CancelFunc
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, dir: t.TempDir(), plan: testPlan(),
		tasks: map[string][]taskPlan{
			"M1": {testTask("T1", nil, "cart/add"), testTask("T2", nil, "cart/sum")},
			"M2": {testTask("T1", nil, "checkout")},
		},
		files:  map[string]string{"README.md": "a shop"},
		snaps:  map[string]map[string]string{},
		places: map[string]map[string]string{},
		on:     map[string]func(context.Context, Job) (Result, error){},
	}
	w.clock = &tick{now: time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC), timers: map[chan time.Time]time.Time{}, touch: func() { _ = w.touch(t.Context()) }}
	w.command = map[string]func(map[string]string) (int, string){
		"check cart":     wants("cart/add/T1.txt", "cart/sum/T2.txt"),
		"check checkout": wants("checkout/T1.txt"),
	}
	return w
}

// wants is a command that succeeds when each file holds "good".
func wants(names ...string) func(map[string]string) (int, string) {
	return func(files map[string]string) (int, string) {
		for _, name := range names {
			if files[name] != "good" {
				return 1, name + " is " + files[name]
			}
		}
		return 0, "ok"
	}
}

// touch counts one call from the engine to the outside, and is where the
// process dies.
func (w *world) touch(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	if w.dies != nil && w.dies() {
		w.kill()
	}
	return ctx.Err()
}

// process is one kode process with its own connection to state.db.
type process struct {
	*Engine
	db *sqlite.LazyDB
	w  *world
	// opening is called while the crew and the workspace are being opened.
	opening func(ctx context.Context) error
	// waits is what Options.Waiting answers.
	waits atomic.Bool
	alone atomic.Bool // nobody is there to decide
	// known are the agents whose conversation this process has.
	mu    sync.Mutex
	known map[string]bool
}

func (w *world) process() *process {
	p := &process{db: sqlite.NewLazy(filepath.Join(w.dir, "state.db"), Migrations()), w: w, known: map[string]bool{}}
	w.t.Cleanup(func() { _ = p.db.Close() })
	p.Engine = New(Options{DB: p.db.DB, Dir: filepath.Join(w.dir, "teamwork"), Clock: w.clock, Scrub: memory.ScrubSecrets, Waiting: p.waits.Load, Alone: p.alone.Load,
		Open: func(ctx context.Context, _ string) (Crew, Workspace, error) {
			if p.opening != nil {
				if err := p.opening(ctx); err != nil {
					return nil, nil, err
				}
			}
			return p, disk{w}, nil
		},
		Notify: func(line string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.lines = append(w.lines, line)
			if w.dies != nil && w.dies() {
				w.kill()
			}
		},
		Decided: func(_ context.Context, decisions []string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.lines = append(w.lines, "decided: "+strings.Join(decisions, "; "))
		}})
	return p
}

// approved creates a run whose first specification is approved.
func (p *process) approved(spec string) string {
	p.w.t.Helper()
	id, err := p.Create(p.w.t.Context(), spec)
	if err != nil {
		p.w.t.Fatalf("Create: %v", err)
	}
	if err := p.Approve(p.w.t.Context(), id, 1); err != nil {
		p.w.t.Fatalf("Approve: %v", err)
	}
	return id
}

func (p *process) mustRun(id string, want RunState) Status {
	p.w.t.Helper()
	st, err := p.Engine.Run(p.w.t.Context(), id)
	if err != nil {
		p.w.t.Fatalf("Run: %v", err)
	}
	if st.State != want {
		p.w.t.Fatalf("the run is %s (%s), want %s", st.State, st.Reason, want)
	}
	return st
}

func (p *process) state(id string) *state {
	p.w.t.Helper()
	st, err := loadState(p.w.t.Context(), p.sql(), id)
	if err != nil {
		p.w.t.Fatal(err)
	}
	return st
}

func (p *process) sql() *sql.DB {
	p.w.t.Helper()
	db, err := p.db.DB(p.w.t.Context())
	if err != nil {
		p.w.t.Fatal(err)
	}
	return db
}

// Run plays an agent.
func (p *process) Run(ctx context.Context, job Job) (Result, error) {
	w := p.w
	if err := w.touch(ctx); err != nil {
		return Result{}, err
	}
	p.mu.Lock()
	if job.FollowUp && !p.known[job.Name] {
		w.t.Errorf("%s is told to go on, but this process has never run it", job.Name)
	}
	p.known[job.Name] = true
	p.mu.Unlock()
	w.mu.Lock()
	w.jobs = append(w.jobs, job)
	w.mu.Unlock()
	act := w.on[job.Name]
	if act == nil {
		act = w.usual
	}
	res, err := act(ctx, job)
	if err == nil && res.Usage == (Usage{}) {
		res.Usage = Usage{InputTokens: 100, CachedTokens: 40, OutputTokens: 10, CostUSD: 0.01}
	}
	if err == nil {
		err = w.touch(ctx)
	}
	return res, err
}

func must(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func says(answer any) Result { return Result{Answer: must(answer), Finished: true} }

func passes() Result {
	return says(gateAnswer{Verdict: verdictPass, Checked: []string{"the diff"}})
}

func fails(findings ...finding) Result {
	return says(gateAnswer{Verdict: verdictFail, Checked: []string{"the diff"}, Findings: findings})
}

func blocking(file, text string) finding {
	return finding{Severity: severityBlocking, File: file, Line: 1, Text: text}
}

// usual is what an agent does when nothing goes wrong.
func (w *world) usual(_ context.Context, job Job) (Result, error) {
	milestoneID, _, _ := strings.Cut(job.Name, ".")
	switch job.Role {
	case RoleOrchestrator:
		switch {
		case strings.HasPrefix(job.Name, "plan."):
			return says(w.plan), nil
		case strings.HasSuffix(job.Name, ".handoff"):
			return says(handoffAnswer{Next: "go on after " + milestoneID, Decisions: []string{"kept simple"}}), nil
		case strings.Count(job.Name, ".") > 1: // about a task that failed
			return says(replanAnswer{Decision: decisionRefuse, Reason: "the task is right as it is"}), nil
		}
		return says(tasksAnswer{Tasks: w.tasks[milestoneID]}), nil
	case RoleExplorer:
		return says(explorerAnswer{Answer: "it is in README.md", Places: []string{"README.md:1"}}), nil
	case RoleWorker:
		w.write(job, "good")
		return says(workerAnswer{Status: workerDone, Summary: "I thought long about " + job.Name, Claims: []string{job.Name + " works"}}), nil
	case RoleSuccessAuditor:
		return w.audits(job, nil), nil
	}
	return passes(), nil
}

// write puts text into the file each task writes in each path it owns.
func (w *world) write(job Job, text string) {
	taskID := strings.Split(job.Name, ".")[1]
	for _, dir := range job.Access.Owned {
		w.put(job.Place, dir+"/"+taskID+".txt", text)
	}
}

// read is the text of a file in place. Other agents open and close theirs meanwhile.
func (w *world) read(place Place, file string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.places[place.Name][file]
}

func (w *world) put(place Place, file, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.places[place.Name] == nil {
		w.t.Errorf("a write to %s, which is not open", place.Name)
		return
	}
	w.places[place.Name][file] = text
}

// audits is the answer of the final auditor: met, but for what unmet names.
func (w *world) audits(job Job, unmet map[string]string) Result {
	var out successAnswer
	for _, id := range []string{"R1", "R2", "R3"} {
		if !strings.Contains(job.Prompt, "id: "+id) {
			continue
		}
		v := requirementVerdict{ID: id, Verdict: verdictMet, Reason: "seen in README.md"}
		if why := unmet[id]; why != "" {
			v.Verdict, v.Reason = verdictNotMet, why
		}
		out.Requirements = append(out.Requirements, v)
	}
	return says(out)
}

// names are the agents that ran, in the order they started, a "+" for each
// time one was told to go on.
func (w *world) names() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, j := range w.jobs {
		if j.FollowUp {
			out = append(out, j.Name+"+")
		} else {
			out = append(out, j.Name)
		}
	}
	return out
}

// job returns the last job of an agent.
func (w *world) job(name string) Job {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, j := range slices.Backward(w.jobs) {
		if j.Name == name {
			return j
		}
	}
	w.t.Fatalf("no agent %s ran", name)
	return Job{}
}

func (w *world) told(part string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.lines, func(line string) bool { return strings.Contains(line, part) })
}

// disk is the workspace of the world.
type disk struct{ w *world }

func (d disk) Location() string { return "/worktrees/shop (branch kode/shop)" }

func (d disk) Snapshot(ctx context.Context) (string, error) {
	if err := d.w.touch(ctx); err != nil {
		return "", err
	}
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	name := fmt.Sprintf("tree-%.8x", sha256.Sum256([]byte(fmt.Sprint(d.w.files)))) // maps print in order
	d.w.snaps[name] = maps.Clone(d.w.files)
	return name, nil
}

func (d disk) Diff(ctx context.Context, since string) (Diff, error) {
	if err := d.w.touch(ctx); err != nil {
		return Diff{}, err
	}
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	base, ok := d.w.snaps[since]
	if !ok {
		return Diff{}, fmt.Errorf("no snapshot %q", since)
	}
	var out Diff
	for _, name := range slices.Sorted(maps.Keys(d.w.files)) {
		if was, now := base[name], d.w.files[name]; was != now {
			out.Files = append(out.Files, name)
			out.Text += fmt.Sprintf("--- %s\n-%s\n+%s\n", name, was, now)
		}
	}
	return out, nil
}

func (d disk) Open(ctx context.Context, name string) (Place, error) {
	if err := d.w.touch(ctx); err != nil {
		return Place{}, err
	}
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	if d.w.full != nil {
		return Place{}, d.w.full
	}
	if was, open := d.w.places[name]; open {
		before, kept := d.w.places[name+" before"], ""
		for _, file := range slices.Sorted(maps.Keys(was)) {
			if was[file] != before[file] {
				kept += file + "\n"
			}
		}
		return Place{Name: name, Kept: kept}, nil
	}
	d.w.places[name] = maps.Clone(d.w.files)
	d.w.places[name+" before"] = maps.Clone(d.w.files)
	return Place{Name: name}, nil
}

func (d disk) Scratch(ctx context.Context, name string) (Place, error) {
	place, err := d.Open(ctx, name)
	place.ScratchDir = "scratch-" + name
	return place, err
}

func (d disk) Submit(ctx context.Context, place Place, access Access) ([]string, string, error) {
	if err := d.w.touch(ctx); err != nil {
		return nil, "", err
	}
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	before, after := d.w.places[place.Name+" before"], d.w.places[place.Name]
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if after[name] == before[name] {
			continue
		}
		if err := access.MayWrite(name); err != nil {
			return nil, err.Error(), nil
		}
		changed = append(changed, name)
	}
	for _, name := range changed {
		d.w.files[name], before[name] = after[name], after[name]
	}
	return changed, "", nil
}

func (d disk) MayRun(check Check) error {
	if why := d.w.never[check.Command]; why != "" && !check.Approved {
		return errors.New(why)
	}
	return nil
}

func (d disk) Run(ctx context.Context, check Check) (int, string, error) {
	if err := d.w.touch(ctx); err != nil {
		return 0, "", err
	}
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	command := check.Command
	d.w.ran = append(d.w.ran, command)
	if check.Approved {
		d.w.approved = append(d.w.approved, command)
	}
	if why := d.w.refused[command]; why != "" {
		return 0, "", errors.New(why)
	}
	run := d.w.command[command]
	if run == nil {
		return 127, "command not found: " + command, nil
	}
	exitCode, output := run(d.w.files)
	return exitCode, output, nil
}

func (d disk) Close(ctx context.Context, place Place) error {
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	delete(d.w.places, place.Name)
	delete(d.w.places, place.Name+" before")
	return ctx.Err()
}

// closed checks that every place was given back.
func (w *world) closed() {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for name := range w.places {
		w.t.Errorf("the place %s was never closed", name)
	}
}
