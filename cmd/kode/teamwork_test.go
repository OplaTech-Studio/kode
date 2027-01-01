package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const smallSpec = `---
goal: Build a shop
workspace: this repository
in_scope: [cart, checkout]
requirements:
  - {id: R1, text: The cart is there, command: test -s cart.txt}
budget: {usd: 3, tokens: 1000, minutes: 60}
---
A shop.
`

func newTeamworkForTest(t *testing.T) *teamworkUI {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, "http://127.0.0.1:1/v1", "")
	a, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	a.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
	var out lockedTestBuf
	a.activity = ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)
	tw := newTeamworkUI(t.Context(), a, func(string) bool { return false })
	tw.repo = func(context.Context) (string, error) { return "", nil } // these tests run no git
	return tw
}

func TestOnlyTheVerbsOfTeamworkAreNoGoals(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	for _, tc := range []struct{ args, prompt, err string }{
		{"a shop with a cart", "<goal>\na shop with a cart\n</goal>", ""},
		{"pause the billing job at night", "<goal>\npause the billing job at night\n</goal>", ""},
		{"status", "", "no teamwork run in this repository"},
		{"cancel it", "", "no teamwork run in this repository"},
		{"raise usd=5", "", "no teamwork run in this repository"},
		{"revise the goal", "", "no teamwork run in this repository"},
	} {
		res, err := tw.command(t.Context(), tc.args)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) || !strings.Contains(res.AgentPrompt, tc.prompt) {
			t.Errorf("%q: %q, %v", tc.args, res.AgentPrompt, err)
		}
	}
	if res, err := tw.command(t.Context(), ""); err != nil || !strings.HasPrefix(res.Output, "no teamwork run in this repository\nusage: ") {
		t.Errorf("who only looks: %q, %v", res.Output, err)
	}
	tw.app.SandboxStatus.Available = false
	if _, err := tw.command(t.Context(), "a shop"); err == nil || !strings.Contains(err.Error(), "needs the OS sandbox") {
		t.Errorf("without a sandbox: %v", err)
	}
}

func TestTheUserIsAskedAboutASpecificationThatCanRun(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	var asked []string
	ask := func(answer artifact.Outcome) func(string) (artifact.Decision, error) {
		return func(approving string) (artifact.Decision, error) {
			asked = append(asked, approving)
			return artifact.Decision{Outcome: answer}, nil
		}
	}
	if _, ok, err := tw.reviewSpec("teamwork shop", smallSpec, ask(artifact.OutcomeApproved)); ok || err != nil {
		t.Errorf("a plan that nobody asked to be a specification is taken for one: %v", err)
	}
	if _, err := tw.command(t.Context(), "a shop"); err != nil {
		t.Fatal(err)
	}
	var dec artifact.Decision
	var ok bool
	var err error
	for text, problem := range map[string]string{
		"# a plan": "must start with YAML",
		strings.Replace(smallSpec, "test -s cart.txt", "check --token=ZEBRA-fake1", 1):      "holds what looks like a password",
		strings.Replace(smallSpec, "The cart is there", "It takes password=ZEBRA-fake1", 1): "the text of requirement R1 holds what looks like a password",
	} {
		dec, ok, err = tw.reviewSpec("Teamwork shop", text, ask(artifact.OutcomeApproved))
		if !ok || err != nil || dec.Outcome != artifact.OutcomeChangesRequested || !strings.Contains(dec.Reason, problem) || len(asked) > 0 {
			t.Errorf("want %q: %+v, %v, %v, asked %q", problem, dec, ok, err, asked)
		}
	}
	for _, answer := range []artifact.Outcome{artifact.OutcomeChangesRequested, artifact.OutcomeRejected} {
		if dec, ok, err = tw.reviewSpec("teamwork shop", smallSpec, ask(answer)); !ok || err != nil || dec.Outcome != answer {
			t.Errorf("answer %v: %+v, %v, %v", answer, dec, ok, err)
		}
	}
	if len(asked) != 2 {
		t.Fatalf("asked %d times", len(asked))
	}
	// Without the user nothing begins that costs more than usual or needs the network.
	nobody := func(string) (artifact.Decision, error) {
		return artifact.Decision{Outcome: artifact.OutcomeApproved, Mode: agent.ModeAuto, Unasked: true}, nil
	}
	for text, why := range map[string]string{
		strings.Replace(smallSpec, "usd: 3", "usd: 50", 1):                               "may use more than $5",
		strings.Replace(smallSpec, "---\nA shop", "allow_network: true\n---\nA shop", 1): "allows the network",
	} {
		if dec, ok, err = tw.reviewSpec("teamwork shop", text, nobody); !ok || err != nil || dec.Outcome != artifact.OutcomeChangesRequested || !strings.Contains(dec.Reason, why) {
			t.Errorf("want %q: %+v, %v, %v", why, dec, ok, err)
		}
	}
	for _, want := range []string{"up to $3.00, 60 minutes", "The price of test-main is not known", "only 1 requirements", "/swarm"} {
		if !strings.Contains(asked[0], want) {
			t.Errorf("the user is not told %q: %s", want, asked[0])
		}
	}
	if _, ok, err := tw.reviewSpec("cache plan", "# a plan", ask(artifact.OutcomeApproved)); ok || err != nil {
		t.Errorf("the plan for something else is taken for a specification: %v", err)
	}
	if ids, err := tw.engine.Runs(t.Context()); err != nil || len(ids) > 0 {
		t.Errorf("there are the runs %q, %v", ids, err)
	}
}

// Who closes kode while the specification is written, and resumes the session, gets
// the run and not a plan like any other.
func TestAResumedSessionKnowsThatASpecificationWasAskedFor(t *testing.T) {
	t.Parallel()
	user := func(text string) llm.Message { return llm.Message{Role: llm.RoleUser, Content: text} }
	summary := func(turn, text string) llm.Message {
		return user("[Session Compaction Checkpoint]\n<checkpoint>\nwhat was done\n</checkpoint>\n<user_message turn=\"" + turn + "\">\n" + text + "\n</user_message>")
	}
	started := llm.Message{Role: llm.RoleTool, Content: "The user approved plan \"teamwork shop\". The teamwork run tw-1 " + runStarted + "."}
	for name, tc := range map[string]struct {
		history  []llm.Message
		scoping  bool
		revising string
	}{
		"asked for":                        {[]llm.Message{user(scopingPrompt("a shop")), user("go on")}, true, ""},
		"a new version":                    {[]llm.Message{user(scopingPrompt("a shop")), started, user(ui.ReviseOpening + "tw-1: with a cart\n\nAsk me")}, true, "tw-1"},
		"started already":                  {[]llm.Message{user(scopingPrompt("a shop")), started, user("thanks")}, false, ""},
		"after a summary":                  {[]llm.Message{summary("stopped before its end", scopingPrompt("a shop"))}, true, ""},
		"a later version, after a summary": {[]llm.Message{summary("stopped before its end", ui.ReviseOpening+"tw-1: with a cart")}, true, "tw-1"},
		"it has run, before a summary":     {[]llm.Message{summary("answered", scopingPrompt("a shop")), user("thanks")}, false, ""},
		"only the summary says so":         {[]llm.Message{user("[Session Compaction Checkpoint]\n<checkpoint>\n" + scopingPrompt("a shop") + "\n</checkpoint>")}, false, ""},
		"something else":                   {[]llm.Message{user("plan a cache")}, false, ""},
		"an answer quotes":                 {[]llm.Message{{Role: llm.RoleAssistant, Content: scopingPrompt("a shop")}}, false, ""},
	} {
		tw := &teamworkUI{history: func() []llm.Message { return tc.history }}
		if scoping, revising := tw.asked(); scoping != tc.scoping || revising != tc.revising {
			t.Errorf("%s: %v, %q", name, scoping, revising)
		}
	}
}

// What the provider has in its cache counts for a tenth against the limit, so it does
// in what the user reads.
func TestTheStatusCountsTokensAsTheLimitDoes(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	st := teamwork.Status{ID: "tw-1", State: teamwork.RunPaused, Usage: teamwork.Usage{InputTokens: 1_000_000, CachedTokens: 900_000, OutputTokens: 10_000}, Limits: teamwork.Limits{Tokens: 5_000_000}}
	if got := tw.statusText(st); !strings.Contains(got, " 200k of 5M tokens") {
		t.Errorf("the status says %q", got)
	}
}

func TestTheLogSaysWhenNobodyApproved(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	id, err := tw.engine.Create(t.Context(), smallSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.engine.ApproveUnanswered(t.Context(), id, 1); err != nil {
		t.Fatal(err)
	}
	seen, err := tw.engine.Overview(t.Context(), id)
	if err != nil || len(seen.Log) == 0 || seen.Log[0].Agent != "" || seen.Log[0].Text != "version 1, as nobody answered" {
		t.Errorf("the log is %+v, %v", seen.Log, err)
	}
}

func TestTheLimitsOfARunAreRaised(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	id, err := tw.engine.Create(t.Context(), smallSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.engine.Approve(t.Context(), id, 1); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"raise", "raise usd", "raise usd=-1", "raise usd=many", "raise minutes=NaN", "raise minutes=1.5", "raise colour=5", "raise usd=1"} {
		if _, err := tw.command(t.Context(), bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	if _, err := tw.command(t.Context(), "raise usd=9 minutes=90"); err != nil {
		t.Fatal(err)
	}
	res, err := tw.command(t.Context(), "status")
	if err != nil || !strings.Contains(res.Output, "of $9.00") || !strings.Contains(res.Output, "of 90 minutes") || !strings.Contains(res.Output, "Build a shop") {
		t.Errorf("%v\n%s", err, res.Output)
	}
	if _, err := tw.command(context.Background(), "cancel"); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.command(t.Context(), "resume"); err == nil || !strings.Contains(err.Error(), "is cancelled") {
		t.Errorf("a cancelled run goes on: %v", err)
	}
}

func TestMilestonesArePinnedByTheirState(t *testing.T) {
	t.Parallel()
	var got []ui.TodoStatus
	for _, state := range []teamwork.MilestoneState{teamwork.MilestonePassed, teamwork.MilestoneReady, teamwork.MilestoneInReview, teamwork.MilestoneBlocked} {
		got = append(got, milestoneItems(teamwork.Status{Milestones: []teamwork.MilestoneStatus{{ID: "M0", State: teamwork.MilestoneCancelled}, {ID: "M1", State: state, Tasks: []teamwork.TaskStatus{{ID: "T1"}}}}})[0].Status)
	}
	if want := []ui.TodoStatus{ui.TodoCompleted, ui.TodoPending, ui.TodoInProgress, ui.TodoInProgress}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNamesAndPathsFitTheRestOfKode(t *testing.T) {
	t.Parallel()
	if got := agentLabel("M1.T2.r1.Worker"); got != "m1-t2-r1-worker" {
		t.Errorf("the label is %q", got)
	}
}

func TestCommandsTakeTheIDOfARun(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	var ids []string
	for _, goal := range []string{"Build a shop", "Build a bank"} {
		id, err := tw.engine.Create(t.Context(), strings.Replace(smallSpec, "Build a shop", goal, 1))
		if err == nil {
			err = tw.engine.Approve(t.Context(), id, 1)
		}
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	older, newer := ids[0], ids[1]
	for _, tc := range []struct{ args, want, err string }{
		{"status", newer + " is ready: Build a bank", ""},
		{"status", "also not finished: " + older, ""},
		{"status " + older, older + " is ready: Build a shop", ""},
		{"status tw-unknown", "", "tw-unknown"},
		{"raise " + older + " usd=8", "raised", ""},
		{"status " + older, "of $8.00", ""},
		{"a third goal", newer + " is not finished and stays as it is", ""},
		{"cancel " + older + " no time", older + " is cancelled", ""},
		{"resume " + older, "", "is cancelled"},
	} {
		res, err := tw.command(t.Context(), tc.args)
		if tc.err == "" && (err != nil || !strings.Contains(res.Output, tc.want)) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%q: %v\n%s", tc.args, err, res.Output)
		}
	}
	if err := tw.app.Authorizer.SetMode(agent.ModePlan); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.command(t.Context(), "resume"); err == nil || !strings.Contains(err.Error(), "plan mode") {
		t.Errorf("it goes on in plan mode: %v", err)
	}
	release, err := config.TryLockDir(filepath.Join(tw.app.Workspace.ProjectStateDir, "teamwork", newer, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := tw.command(t.Context(), "resume"); err == nil || !strings.Contains(err.Error(), "another kode works on") {
		t.Errorf("two work on it: %v", err)
	}
}

func TestACommandUsesWhatItNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		command, name string
		want          bool
	}{
		{"./secret/check.sh --all", "secret", true}, {"cat secret.txt", "secret.txt", true}, {"sh -c 'cat secret.txt'", "secret.txt", true},
		{"python check_data.py", "data", false}, {"make test", "secret", false}, {"", "secret", false},
	} {
		if got := namesPath(commandWords(tc.command), tc.name); got != tc.want {
			t.Errorf("%q names %q: %v", tc.command, tc.name, got)
		}
	}
	patterns := []string{"**/testdata", "keys/*.pem"}
	for file, want := range map[string]string{"a/testdata/x/y": "a/testdata", "a/TestData/x": "a/TestData", "keys/a.pem": "keys/a.pem", "keys/b.pem/x": "keys/b.pem"} {
		if got := matchedPart(file, patterns); got != want {
			t.Errorf("%s is hidden by %s, want %s", file, got, want)
		}
	}
}

func TestTheUserTalksToAnAgentOfARunAndStopsIt(t *testing.T) {
	t.Parallel()
	crew := newTeamworkCrew(newTeamworkForTest(t).app, nil, nil, func() {})
	ctx, _, leave := crew.enter(t.Context(), "m1-t1-worker")
	defer leave()
	if !crew.tell("m1-t1-worker", "mind the names") || crew.tell("m2-t1-worker", "hello") {
		t.Error("only an agent at work can be told something")
	}
	if got := crew.takeTold("m1-t1-worker"); !slices.Equal(got, []string{"mind the names"}) || len(crew.takeTold("m1-t1-worker")) != 0 {
		t.Errorf("it hears %q, and once", got)
	}
	if crew.stop("m2-t1-worker") || ctx.Err() != nil {
		t.Error("another agent was stopped")
	}
	if !crew.stop("m1-t1-worker") || ctx.Err() == nil {
		t.Error("it works on")
	}
}

func TestTheClockStandsStillWhenAllAtWorkWait(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	asking := map[string]bool{}
	tw.asks = func(name string) bool { return asking[name] }
	crew := newTeamworkCrew(tw.app, nil, nil, func() {})
	if tw.waits() {
		t.Error("nothing is at work")
	}
	tw.run = &teamworkRun{id: "tw-1", crew: crew}
	_, _, leave := crew.enter(t.Context(), "m1-t1-worker")
	_, _, leaveToo := crew.enter(t.Context(), checksName)
	asking["main"], asking["m1-t1-worker"] = true, true
	if tw.waits() {
		t.Error("a check still runs")
	}
	asking[checksName] = true
	if !tw.waits() {
		t.Error("both wait for the user")
	}
	leaveToo()
	leave()
	if tw.waits() {
		t.Error("nothing is at work any more")
	}
}

// A limit blocks a run. A provider that refuses is asked again, and the line about it says
// what the user can do.
func TestErrorsThatTryingAgainDoesNotMend(t *testing.T) {
	t.Parallel()
	api := func(code int) error {
		return fmt.Errorf("ask: %w", llm.NewAPIError(&httpclient.StatusError{StatusCode: code}, "m"))
	}
	for _, tc := range []struct {
		err  error
		want bool
		help string
	}{
		{api(http.StatusUnauthorized), false, "/provider"}, {api(http.StatusPaymentRequired), false, "top it up"}, {api(http.StatusNotFound), false, "/model"},
		{fmt.Errorf("%w: $5", llm.ErrSpendCap), true, ""}, {agent.NotSentError{}, true, ""},
		{api(http.StatusTooManyRequests), false, ""}, {api(http.StatusServiceUnavailable), false, ""}, {io.ErrUnexpectedEOF, false, ""}, {nil, false, ""},
	} {
		err := forTheEngine(tc.err)
		if _, got := errors.AsType[teamwork.LastingError](err); got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%v lasts: %v", tc.err, got)
		}
		if tc.help != "" && !strings.Contains(err.Error(), tc.help) {
			t.Errorf("the user reads %q, without %q", err, tc.help)
		}
	}
}

// What was refused for its text is refused again; a key without money is not the
// fault of the conversation.
func TestWhichConversationsAreNotGoneOnWith(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]bool{
		http.StatusBadRequest: true, http.StatusRequestEntityTooLarge: true, http.StatusPaymentRequired: false,
		http.StatusForbidden: false, http.StatusTooManyRequests: false, http.StatusBadGateway: false,
	} {
		err := fmt.Errorf("ask: %w", llm.NewAPIError(&httpclient.StatusError{StatusCode: code}, "m"))
		if got := refusedForItsText(err); got != want {
			t.Errorf("%d: %v", code, got)
		}
	}
	if refusedForItsText(context.Canceled) {
		t.Error("kode was closed, which refuses nothing")
	}
}

func TestAConversationIsSavedNowAndThen(t *testing.T) {
	t.Parallel()
	for every, want := range map[time.Duration]int{0: 3, time.Hour: 1} { // the first step always
		saved := 0
		step := nowAndThen(every, func(*agent.Member) { saved++ })
		for range 3 {
			step(nil)
		}
		if saved != want {
			t.Errorf("every %s: saved %d times in 3 steps, want %d", every, saved, want)
		}
	}
}

func TestACommandThatCanNeverRunIsNoPlan(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	files := &teamworkFiles{app: tw.app, tree: &teamTree{app: tw.app, record: treeRecord{Result: treePlace{Dir: tw.app.Workspace.WorktreeRoot}}}, crew: newTeamworkCrew(tw.app, nil, agent.NewOwnMode(agent.ModeAuto), func() {})}
	for _, tc := range []struct {
		check teamwork.Check
		err   string
	}{
		{teamwork.Check{Command: "go test ./..."}, ""},
		{teamwork.Check{Command: "curl -f http://localhost:8080/health"}, "no network access"},
		{teamwork.Check{Command: "curl -f http://localhost:8080/health", Network: true}, ""},
		{teamwork.Check{Command: "cat secret.txt", Forbidden: []string{"secret.txt"}}, "forbidden"},
		{teamwork.Check{Command: "cat secret.txt", Forbidden: []string{"secret.txt"}, Approved: true}, ""},
	} {
		if err := files.MayRun(tc.check); (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%+v: %v", tc.check, err)
		}
	}
}

func TestABareRepositoryIsNoCheckout(t *testing.T) {
	t.Parallel()
	list := parseWorktreeList("worktree /r/shop.git\nbare\n\nworktree /r/main\nHEAD 1234\nbranch refs/heads/main\n")
	if want := []listedWorktree{{path: "/r/shop.git", bare: true}, {path: "/r/main", branch: "refs/heads/main"}}; !slices.Equal(list, want) {
		t.Errorf("got %+v, want %+v", list, want)
	}
}
