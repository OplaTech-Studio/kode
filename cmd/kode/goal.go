package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	goalUsage    = `usage: /goal [check="<command>"] [x<turns>] [usd=<amount>] <what has to be true>, for example /goal check="go test ./..." all tests pass · /goal stop · /goal resume`
	maxGoalTurns = 500
	// goalPatience is how many turns in a row may end the same way before each next one
	// waits: with the same failure of the check, or without a single tool call. It does not
	// end the goal, see pace.
	goalPatience     = 3
	goalSilent       = "It printed nothing." // so nobody sees whether something changed
	goalStopped      = "stopped"
	goalCheckTimeout = 30 * time.Minute
	goalOutputBytes  = 4 << 10  // for the model
	goalLookedAt     = 64 << 10 // for what has changed

	goalReached    = "GOAL REACHED"
	goalNotReached = "GOAL NOT REACHED"
)

// goalLoop is /goal: the session goes on by itself until a command of the user
// passes, or, without one, until the model has gone through the goal point by
// point and says that all of it holds. It is a wakeSource: what the user types
// goes first. Only the goroutine of the REPL uses it.
type goalLoop struct {
	app       *app
	active    *activeSession
	interrupt func(ctx context.Context) (context.Context, func()) // ends when the user presses Ctrl+C
	say       func(line string)
	tell      func(line, state string) // to who watches the session elsewhere, nil for nobody
	pin       func(*ui.GoalState)      // shows it above the input box, or no more
	history   func() []llm.Message     // of the conversation that is open
	ready     chan struct{}
	terminal  bool // whether the session stays open after a turn

	goal, check string // no goal when goal is ""
	args        string // as typed
	sessionID   string
	turns, most int     // most is 0 where the user has set no limit: nothing else may end a night's work
	usd, spent  float64 // the limit, and what the session had cost before
	asked       bool    // the model was asked to go through the goal, or to show why the check cannot pass
	unseen      bool    // the model has chosen the check in auto mode, where nobody read it
	network     string  // whether the check has it: "" as long as it was not asked for, else goalOnline or why not
	same, idle  int     // turns in a row with the same failure of the check, and with one answer only
	stalled     int     // turns in a row that made no progress (reverted files, repeated work, idle, or stuck check)
	stallKind   string  // why stalled turns made no progress, or "mixed"
	progress    checkProgress
	files       fileProgress
	turnSeen    turnProgress
	failure     string    // what the check says now
	next        string    // what the next turn begins with
	due         time.Time // when the next turn may begin, after one that broke off
	failed      int       // turns in a row that broke off
	beside      bool      // it waits for agents beside the conversation
	cut         bool      // its turn was cut to move the session, and goes on
	running     bool      // a turn has begun and is not over
	checking    bool      // its turn ended and its check still has to run
	checkSteps  int       // steps of the turn whose check is running
	retries     []time.Duration

	began, turnBegan time.Time // began leaves out how long it stood still, and since does not
	since            time.Time
	turnCost         float64 // what the session had cost before the turn
	came             string  // what came of the turn that is over
	now              string  // what the next one is for
	past             []ui.GoalTurn
}

const goalOnline = "yes"

var anyNumber = regexp.MustCompile(`\d+(\.\d+)?`)

// asTyped is args with the check as it was meant: the keyboard of a phone makes curly quotes of the
// straight ones by itself, and one dash of two hyphens.
func asTyped(args string) string {
	const begins, opens, closes = "check=“", '“', '”'
	if !strings.HasPrefix(args, begins) {
		return args
	}
	rest, depth := args[len(begins):], 1
	end := strings.IndexFunc(rest, func(r rune) bool {
		switch r {
		case opens:
			depth++
		case closes:
			depth--
		}
		return depth == 0
	})
	if end < 0 {
		return args
	}
	said := strings.NewReplacer("‘", "'", "’", "'", "“", `"`, "”", `"`, "—", "--").Replace(rest[:end])
	return `check="` + quotedCheck.Replace(said) + `"` + rest[end+len("”"):]
}

// quotedCheck writes a command as it stands between the quotes of check=.
var quotedCheck = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

var goalOption = regexp.MustCompile(`^(?:check="((?:[^"\\]|\\.)*)"|x(\d+)|usd=(\d+(?:\.\d+)?))(?:\s+|$)`)

// parseGoal reads the options in front of the goal.
func parseGoal(args string) (g goalLoop, err error) {
	for {
		args = asTyped(args)
		m := goalOption.FindStringSubmatch(args)
		if m == nil {
			break
		}
		switch {
		case strings.HasPrefix(m[0], "check="):
			if m[1] == "" {
				return g, errors.New(goalUsage)
			}
			g.check = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(m[1])
		case m[2] != "":
			if g.most, err = strconv.Atoi(m[2]); err != nil || g.most < 1 || g.most > maxGoalTurns {
				return g, fmt.Errorf("a goal has between 1 and %d turns", maxGoalTurns)
			}
		default:
			if g.usd, err = strconv.ParseFloat(m[3], 64); err != nil || g.usd <= 0 {
				return g, errors.New("usd is the most that the goal may cost, more than 0")
			}
		}
		args = args[len(m[0]):]
	}
	if g.goal = strings.TrimSpace(args); g.goal == "" {
		return g, errors.New(goalUsage)
	}
	if strings.HasPrefix(g.goal, "check=") { // or it would be a part of the goal, which goes on without a check
		return g, errors.New("the command of check= has to stand in quotes · " + goalUsage)
	}
	if g.check == "" && g.most == 1 {
		return g, errors.New("without a check a goal needs 2 turns or more: the model goes through it once more before it counts")
	}
	return g, nil
}

// command is /goal.
func (g *goalLoop) command(ctx context.Context, args string) (slash.Result, error) {
	args = strings.TrimSpace(args)
	if args == "stop" && g.goal == "" && g.app.dropGoOn != nil && g.app.dropGoOn() {
		return slash.Result{Output: goOnDropped}, nil
	}
	switch {
	case args == "":
		return slash.Result{Output: ui.TermSafe(g.app.goalPage()), Markdown: true}, nil
	case g.goal == "" && args == "stop" && !g.app.hasGoal(g.active.currentID()):
		return slash.Result{}, errors.New("there is no goal · " + goalUsage)
	case args == "stop":
		if g.goal != "" {
			return slash.Result{Output: g.stop()}, nil
		}
		g.sessionID = g.active.currentID() // one from before, of the conversation that is open
		g.app.goalDropped.Store(true)
		return slash.Result{Output: g.end("dropped, so /goal resume does not go on with it")}, nil
	}
	before := savedGoal{Seen: true} // a new one, which the user has typed
	var err error
	if args == goalResume && g.goal == "" {
		if before, err = g.app.loadGoal(g.active.currentID()); err != nil {
			return slash.Result{}, err
		}
		args = before.Args
	}
	set, err := parseGoal(args)
	if err != nil {
		return slash.Result{}, err
	}
	// Who goes on with a goal that had used up a limit gives it that one once more.
	if set.most > 0 && before.Turns >= set.most {
		before.Turns, before.Took, before.Past = 0, 0, nil
	}
	if set.usd > 0 && before.Spent >= set.usd {
		before.Spent = 0
	}
	if !g.terminal {
		return slash.Result{}, errors.New("/goal needs a terminal, where the session stays open for its next turns; kode --bg \"/goal ...\" works on by itself")
	}
	if g.app.loopStatus.Load() != nil {
		return slash.Result{}, errors.New("a loop or a goal is running already; /loop stop or /goal stop ends it")
	}
	before.Args = args
	if err := g.begin(set, before); err != nil {
		return slash.Result{}, goalCapError(set.usd, err)
	}
	g.unseen = !before.Seen || g.app.modeStarted.Load() && g.app.autoMode()
	g.turnBegins(ctx)
	how := "you say when it holds, and go through it once more then"
	line := "kode goes on until the model has shown that it holds"
	if g.check != "" {
		how = "kode runs this command after each of your turns, in the sandbox, and the work is over when it passes: " + g.check +
			"\nMake it pass by doing the work, never by changing what it checks. What fails in it for a reason outside the goal, such as a place that your sandbox closes, is not yours to repair: " +
			"change neither code nor tests for that, and once all else is done end your answer with the line " + goalNotReached + ": and that reason"
		line = "kode goes on until this passes: " + ui.TermSafe(g.check)
	}
	most, asks := "", ""
	if g.most > 0 {
		most = fmt.Sprintf(" · %d turns at most", g.most)
	}
	if !g.app.autoMode() { // who leaves now finds it at its first question
		asks = "\nIt stops at each question about a command or a file; in auto mode it goes on alone"
	}
	return slash.Result{
		Output: line + most + " · /goal stop ends it" + asks,
		AgentPrompt: ui.GoalOpening + "\n\n<goal>\n" + textutil.EscapeTag(g.goal, "goal") + "\n</goal>\n\nHow it goes: it is at work now, so start no mode for it; " + how +
			".\nDo not end a turn to ask whether to go on. What only I can decide and all the rest depends on, ask with ask_user; decide anything else and say what you decided. " + ui.MyLanguage,
	}, nil
}

// goalCapError puts a spend-cap failure from setting /goal usd= into words for a person,
// with what they can do instead.
func goalCapError(usd float64, err error) error {
	why := ui.TermSafe(strings.TrimPrefix(err.Error(), llm.ErrSpendCap.Error()+": "))
	if strings.Contains(why, "pricing in ~/.kode/config.yaml") {
		return fmt.Errorf("cannot limit this goal to %s: %s · add pricing there, pick a priced model with /model, or run /goal without usd= (such as x10)", ui.Dollars(usd), why)
	}
	return fmt.Errorf("cannot limit this goal to %s: %s · pick another model with /model, or run /goal without usd= (such as x10)", ui.Dollars(usd), why)
}

// begin takes set as the goal, with what before has used of it.
func (g *goalLoop) begin(set goalLoop, before savedGoal) error {
	spent := g.app.LLMRouter.Summary().TotalCostUSD - before.Spent
	if set.usd > 0 { // also within a turn, and for what its sub-agents send; 0 would be no limit
		if err := g.app.LLMRouter.SetGoalCap(max(spent+set.usd, math.SmallestNonzeroFloat64)); err != nil {
			return err
		}
	}
	g.goal, g.check, g.most, g.usd, g.args, g.unseen = set.goal, set.check, set.most, set.usd, before.Args, !before.Seen
	g.turns, g.progress, g.failure, g.next, g.asked, g.network = before.Turns, checkProgress{}, "", "", false, ""
	g.files.reset()
	g.turnSeen.reset()
	g.checking, g.checkSteps = false, 0
	g.userCame()
	g.app.goalDropped.Store(false)
	g.app.goalEnds.Store(false)
	g.sessionID, g.spent = g.active.currentID(), spent
	g.began, g.past, g.now = time.Now().Add(-before.Took), before.Past, ""
	if g.since = before.Since; g.since.IsZero() {
		g.since = g.began
	}
	return nil
}

// Ready implements wakeSource.
func (g *goalLoop) Ready() <-chan struct{} { return g.ready }

// Take implements wakeSource.
func (g *goalLoop) Take() (sentLine, bool) {
	if g.goal == "" || g.movedOn() || g.stopped() {
		return sentLine{}, false
	}
	if g.checking {
		return sentLine{checkGoal: true}, true
	}
	if tasks, _ := g.app.atWork(); g.next == "" && g.beside && len(tasks) == 0 && g.app.later.describe() == "" {
		g.next = "This is from kode, not a message from the user. What you left at work is over. Look at what came of it, and go on with the goal."
	}
	if g.next == "" || time.Now().Before(g.due) {
		return sentLine{}, false
	}
	text := g.next
	g.next = ""
	g.app.goesOn.Store(nil)
	return sentLine{text: ui.ContextBlock("goal_status", text), fromTeam: true}, true
}

// says says a line that whoever watches the session elsewhere has to hear as well.
func (g *goalLoop) says(line string) { g.saysOf(line, "") }

// over ends the goal and says how.
func (g *goalLoop) over(how string) {
	state := fleet.NoteNo
	switch {
	case strings.HasPrefix(how, "reached"):
		state = fleet.NoteYes
	case how == goalStopped: // by the user, or with an error that stands there as well
		state = ""
	}
	g.saysOf(g.end(how), state)
}

func (g *goalLoop) saysOf(line, state string) {
	g.say(line)
	if g.tell != nil {
		g.tell(line, state)
	}
	if b := g.app.background; b != nil {
		b.tellPlace(b.ctx)
	}
}

// movedOn ends the goal when another conversation is open than the one it is for.
func (g *goalLoop) movedOn() bool {
	if g.sessionID == g.active.currentID() {
		return false
	}
	g.over("stopped, as its conversation is closed")
	return true
}

// stopped ends the goal when the user has said so beside a turn that was over by then.
func (g *goalLoop) stopped() bool {
	if !g.app.goalEnds.Load() {
		return false
	}
	g.saysOf(g.stop(), "")
	return true
}

// stop is the end that the user has asked for. What the model waits for would begin the next turn, and
// one that was cut off would go on.
func (g *goalLoop) stop() string {
	g.app.later.drop()
	g.app.background.stopResuming()
	return g.end(goalStopped)
}

// turnFailed ends the goal after a turn that the user or a limit has ended. After any
// other error it goes on later, however often.
func (g *goalLoop) turnFailed(err error) {
	switch {
	case g.goal == "", g.movedOn():
		return
	case g.spentAll() != "":
		g.turns++ // it worked until the money was gone
		g.came = "its money was used up"
		g.turnOver(g.turns)
		g.over(g.spentAll())
		return
	case unsent(err) && (g.next != "" || g.beside):
		g.running = false
		return // a message of the user's, in front of the next turn of the goal
	case endsTheRest(err) || unsent(err):
		g.saysOf(g.stop(), "")
		return
	}
	wait := llm.NextTry(g.retries, g.failed, err)
	g.failed++
	g.came, g.now = "broke off: "+oneLine(scrubSecretsOnly(err.Error())), "the model goes on after an error"
	g.turnOver(g.turns + 1)
	help := ""
	if llm.Refused(err) { // it waits for the user, who may come back to this line alone
		help = strings.TrimSuffix(" · "+modelErrorHint(err), " · ")
	}
	g.next = "This is from kode, not a message from the user. The last turn broke off: " + oneLine(scrubSecretsOnly(err.Error())) +
		". See how much of it is done, and go on with the goal."
	g.showStatus("it goes on at " + time.Now().Add(wait).Format("15:04") + " · " + g.came + help) // the time first, as the line is cut
	g.wait(wait)
	g.app.diary.pauses(wait, err)
	g.goesOnAt("the goal", err, g.due)
}

// wait has the next turn begin after d.
func (g *goalLoop) wait(d time.Duration) {
	g.due, _ = wakeAfter(d, g.wake)
	g.app.waitsUntil(g.due)
}

func (g *goalLoop) wake() {
	select {
	case g.ready <- struct{}{}:
	default:
	}
}

// turnEnded looks whether the goal is reached, and if not has the next turn begin.
func (g *goalLoop) turnEnded(ctx context.Context, outcome agent.TurnOutcome) {
	if g.goal == "" || g.movedOn() || g.stopped() {
		return
	}
	g.turns++
	g.next, g.failed, g.due, g.beside = "", 0, time.Time{}, false // what broke off before is over
	g.app.goesOn.Store(nil)
	tasks, commands := g.app.atWork()
	if len(tasks)+len(commands) > 0 {
		g.app.pace.userCame() // what ends in the background begins the next turn, and the goal counts them
	}
	if len(tasks) > 0 && g.another() {
		g.now = "the model looks at what its sub-agents did"
		g.beside, g.came = true, fmt.Sprintf("%d %s went on with it", len(tasks), textutil.Plural(len(tasks), "sub-agent", "sub-agents"))
		g.turnOver(g.turns)
		g.showStatus(fmt.Sprintf("%d %s at work on it", len(tasks), textutil.Plural(len(tasks), "sub-agent is", "sub-agents are")))
		return
	}
	if waits := g.app.later.describe(); waits != "" && g.another() {
		g.now, g.beside, g.came = "the model "+waits, true, "it waits for something"
		g.turnOver(g.turns)
		g.showStatus("it " + waits)
		return
	}
	g.running, g.checking, g.checkSteps = false, true, outcome.Steps
	g.save("") // keep the turn and its money on disk before a long check starts
	g.checkAndGoOn(ctx, outcome, commands)
}

// checkAfterRestart runs the check of a turn that had finished before the process before
// was ended, so the session does not pay for another turn first.
func (g *goalLoop) checkAfterRestart(ctx context.Context, history []llm.Message) {
	if g.goal == "" || !g.checking || g.movedOn() || g.stopped() {
		return
	}
	var last llm.Message
	if n := len(history); n > 0 && history[n-1].Role == llm.RoleAssistant {
		last = history[n-1]
	}
	g.checkAndGoOn(ctx, agent.TurnOutcome{FinalMessage: last, Steps: g.checkSteps}, nil)
}

// checkAndGoOn looks whether the goal is reached after a turn, ends it when reached or out
// of turns or money, and schedules the next turn otherwise.
func (g *goalLoop) checkAndGoOn(ctx context.Context, outcome agent.TurnOutcome, commands []string) {
	why, next := g.look(ctx, outcome)
	if ctx.Err() != nil {
		return // kode ends, and the goal does not
	}
	g.checking, g.checkSteps = false, 0
	if why == "" {
		why = g.enough()
	}
	if why != "" {
		g.came = why
	}
	g.turnOver(g.turns)
	if why != "" {
		g.over(why)
		return
	}
	g.next = next
	slow, why := g.stuck(ctx, outcome)
	if slow > 0 {
		g.next += "\n\nkode waited before this turn, as " + why + ". What you have tried does not help: look for the cause somewhere else, or go another way."
	}
	if g.check == "" {
		g.says("goal · " + ui.TurnOf(g.turns+1, g.most) + ": " + g.now)
	}
	g.showStatus(g.now)
	if len(commands) > 0 {
		// The turn may wait for its end, or it is a server, which has none.
		stuck := max(1, g.same, g.idle, g.stalled)
		wait := g.retries[min(stuck, len(g.retries))-1]
		g.wait(wait)
		g.showStatus("it goes on at " + g.due.Format("15:04") + ", or once a command in the background ends")
		g.says(fmt.Sprintf("the goal goes on in %s, or once a command in the background ends: %s", plainDuration(wait), ui.TermSafe(commands[0])))
		return
	}
	if slow > 0 {
		g.wait(slow)
		g.showStatus(why + " · it goes on at " + g.due.Format("15:04"))
		g.says(fmt.Sprintf("%s, so the goal goes on slowly: in %s, and with your next message at once · /goal stop ends it", why, plainDuration(slow)))
		return
	}
	g.wake()
}

// enough says which limit ends the goal although it is not reached, or "".
func (g *goalLoop) enough() string {
	if !g.another() {
		return "not reached"
	}
	return g.spentAll()
}

// another reports whether the goal may have one more turn.
func (g *goalLoop) another() bool { return g.most == 0 || g.turns < g.most }

// userCame begins anew what slows the goal down: they may say what helps.
func (g *goalLoop) userCame() {
	g.same, g.idle, g.stalled, g.stallKind = 0, 0, 0, ""
	g.files.seen, g.files.has = nil, false
	g.turnSeen.reset()
}

// stuck says how long the next turn has to wait, and why: the last ones brought nothing.
// Nobody may be there to help, so the goal goes on, but it must not pay for one useless turn
// after the other all night.
func (g *goalLoop) stuck(ctx context.Context, outcome agent.TurnOutcome) (wait time.Duration, why string) {
	var history []llm.Message
	if g.history != nil {
		history = g.history()
	}
	idle := outcome.Steps <= 1
	if g.idle++; !idle {
		g.idle = 0
	}
	files := g.measureFiles(ctx, history)
	turnKnown, turnNew := g.turnSeen.observe(history)
	if g.check != "" {
		return g.stuckWithCheck(idle, files, turnKnown, turnNew)
	}
	return g.stuckWithoutCheck(idle, files, turnKnown, turnNew)
}

func (g *goalLoop) noteStall(kind string) {
	if kind == "" {
		g.stalled, g.stallKind = 0, ""
		return
	}
	if g.stalled == 0 {
		g.stallKind = kind
	} else if g.stallKind != kind {
		g.stallKind = "mixed"
	}
	g.stalled++
}

func checkStallKind(kind checkKind, sameLast bool, files fileState, turnKnown, turnNew bool) string {
	switch {
	case kind == checkSame && !sameLast:
		return "repeat"
	case kind == checkNewNumber && files == filesUnchanged:
		return "unchanged"
	case kind == checkNewWords && turnKnown && !turnNew:
		return "work"
	default:
		return "same"
	}
}

func (g *goalLoop) stuckWithCheck(idle bool, files fileState, turnKnown, turnNew bool) (time.Duration, string) {
	kind, sameLast := g.progress.judge(g.failure)
	silent := strings.HasSuffix(g.failure, goalSilent)
	checkGotOn := (kind == checkNewWords && (files != filesUnchanged || !turnKnown || turnNew)) ||
		(kind == checkNewNumber && files != filesUnchanged)
	if checkGotOn {
		g.same = 0
	}
	g.same++

	checkKindName := checkStallKind(kind, sameLast, files, turnKnown, turnNew)
	var stall string
	switch {
	case idle:
		stall = "idle"
	case files == filesReverted:
		stall = "reverted"
	case !checkGotOn && (!silent || files == filesUnchanged):
		stall = checkKindName
	}
	g.noteStall(stall)

	patience := goalPatience
	if g.idle == 0 && silent {
		patience *= 3
	}
	switch {
	case g.same >= patience:
		return slower(g.same - patience), stallReason(checkKindName, g.same)
	case g.idle >= goalPatience:
		return slower(g.idle - goalPatience), stallReason("idle", g.idle)
	case g.stalled >= goalPatience:
		return slower(g.stalled - goalPatience), stallReason(g.stallKind, g.stalled)
	}
	return 0, ""
}

func (g *goalLoop) stuckWithoutCheck(idle bool, files fileState, turnKnown, turnNew bool) (time.Duration, string) {
	var stall string
	switch {
	case idle:
		stall = "idle"
	case files == filesReverted:
		stall = "reverted"
	case files != filesNew && turnKnown && !turnNew:
		stall = "work"
	}
	g.noteStall(stall)
	switch {
	case g.idle >= goalPatience:
		return slower(g.idle - goalPatience), stallReason("idle", g.idle)
	case g.stalled >= goalPatience:
		return slower(g.stalled - goalPatience), stallReason(g.stallKind, g.stalled)
	}
	return 0, ""
}

// spentAll says that the money for the goal is gone, or "".
func (g *goalLoop) spentAll() string {
	if g.usd == 0 {
		return ""
	}
	if g.app.LLMRouter.Summary().TotalCostUSD-g.spent < g.usd {
		return ""
	}
	return "not reached: its limit of " + ui.Dollars(g.usd) + " is used up"
}

// look reports how the goal stands: why it is over, or what the next turn begins
// with.
func (g *goalLoop) look(ctx context.Context, outcome agent.TurnOutcome) (over, next string) {
	if g.check == "" {
		return g.lookAtAnswer(outcome.FinalMessage.Content)
	}
	g.say("checking the goal: " + ui.TermSafe(g.check)) // elsewhere the line of the goal says it
	g.show(g.turns, "kode checks it: "+g.check)
	ctx, stop := g.interrupt(ctx)
	defer stop()
	code, output, err := g.runCheck(ctx)
	switch {
	case ctx.Err() != nil:
		return goalStopped, ""
	case err != nil && !passes(err):
		return "stopped, as the check cannot run: " + err.Error(), ""
	case err != nil: // as a failure, which the model may mend, and which slows the goal down
		code, output = -1, "[kode could not start it: "+err.Error()+"]"
	case code == 0:
		return "reached", ""
	}
	g.came = fmt.Sprintf("the check ended with exit code %d", code)
	g.now = "the model goes on, as " + g.came
	g.says(fmt.Sprintf("not yet: exit code %d · %s", code, ui.TurnOf(g.turns, g.most)))
	printed, all := goalSilent, goalSilent
	if output = strings.TrimSpace(output); output != "" {
		printed, all = "What it printed last:\n\n"+textutil.TailUTF8(output, goalOutputBytes), textutil.TailUTF8(output, goalLookedAt)
	}
	g.failure = fmt.Sprintf("exit code %d. %s", code, all)
	goOn := "Go on."
	if why := saysNotReached(lastLine(outcome.FinalMessage.Content)); why == "" {
		g.asked = false
	} else if g.asked {
		return "not reached: " + why, ""
	} else {
		g.asked = true
		goOn = "You say that this is no fault of the work. Show it: run something that tells it from what you have changed, and go through the rest of the goal once more. " +
			"Then end with the same line, or go on if it can pass after all."
	}
	return "", fmt.Sprintf("The goal is not reached: %s ended with exit code %d. This is from kode, not a message from the user. %s %s", g.check, code, goOn, printed)
}

// passes reports whether the operating system could not do something now that it may do
// later, as with a full disk or too many processes. A rule of the user stays.
func passes(err error) bool {
	_, system := errors.AsType[syscall.Errno](err)
	return system
}

// lastLine is the last line of an answer, without its Markdown.
func lastLine(answer string) string {
	answer = strings.TrimSpace(answer)
	return strings.Trim(answer[strings.LastIndexByte(answer, '\n')+1:], "*_`# ")
}

// saysNotReached is what keeps the goal from being reached when line says that it is
// not, or "".
func saysNotReached(line string) string {
	why, says := strings.CutPrefix(line, goalNotReached)
	if !says {
		return ""
	}
	return cmp.Or(ui.TermSafe(ui.ClipOneLine(strings.TrimLeft(why, " :-"), 200)), "the model does not say why")
}

// runCheck runs the check without network, and with it once that was allowed: on macOS
// a test cannot even open a port on this machine without, and no work of the model
// would ever make it pass.
func (g *goalLoop) runCheck(ctx context.Context) (code int, output string, err error) {
	check := tools.CheckCommand{Command: g.check, Workspace: g.app.Workspace, Timeout: goalCheckTimeout, Network: g.network == goalOnline, Unseen: g.unseen}
	code, output, err = g.app.Tools.RunCheck(ctx, check)
	why := tools.OfflineFailure(output)
	if err != nil || code == 0 || check.Network || why == "" {
		return code, output, err
	}
	if g.network == "" {
		check.AsksNetwork = "it is the check that kode runs after each turn of the goal, and without network it ended with \"" + oneLine(scrubSecretsOnly(why)) + "\""
		check.Asker = &tools.AgentContext{Name: "main", Authorizer: g.app.Authorizer}
		online, printed, asked := g.app.Tools.RunCheck(ctx, check)
		if asked == nil {
			g.network = goalOnline
			return online, printed, nil
		}
		g.network = asked.Error()
	}
	return code, output + "\n[This check seems to need the network, if only for a port on this machine, and may not have it: " + g.network +
		". Do not change the code for that. When nothing else is wrong, say so.]", nil
}

func (g *goalLoop) lookAtAnswer(answer string) (over, next string) {
	last := lastLine(answer)
	switch why := saysNotReached(last); {
	case g.asked && why != "":
		return "not reached: " + why, ""
	case g.asked && strings.HasPrefix(last, goalReached):
		return "reached, as the model has shown", ""
	}
	g.came, g.now = "answered, but not looked through again yet", "the model goes through it once more before it counts"
	if g.asked {
		g.came = "the model did not say that all of it holds"
	}
	g.asked = true
	return "", "This is from kode, not a message from the user. Go through the goal once more before it counts as reached. Take each point of it, and what follows from it although it is not written there, and show that it holds by running or reading something now, with cases that you have not tried yet. Repair what does not hold. Then end your answer with the line " +
		goalReached + ". Only if something is missing that you cannot do, end it with " + goalNotReached + ": and what that is."
}

// showStatus shows how the goal stands before and in its next turn, with what happens now.
func (g *goalLoop) showStatus(now string) {
	turn := g.turns
	if g.another() {
		turn++
	}
	g.show(turn, now)
	g.save("")
}

// show shows how the goal stands at turn.
func (g *goalLoop) show(turn int, now string) {
	status := "goal, " + ui.TurnOf(turn, g.most)
	g.app.loopStatus.Store(&status)
	before, router := g.spent, g.app.LLMRouter
	st := g.state(turn, now)
	st.Spent = func() float64 { return router.Summary().TotalCostUSD - before }
	g.app.goalState.Store(st)
	g.pin(st)
}

// goalAway is what a goal shows while the provider of its model does not answer, and what it showed
// before.
type goalAway struct{ shown, before *ui.GoalState }

// providerAway has the goal say that nothing is done while the provider of the model does not answer,
// and then again what it said before. Any goroutine may call it.
func (g *goalLoop) providerAway(away bool) {
	st := g.app.goalState.Load()
	switch was := g.app.providerAway.Swap(nil); {
	case away && st != nil && st.Ended.IsZero():
		waits := *st
		waits.Now = "waits until the provider answers again"
		g.app.providerAway.Store(&goalAway{shown: &waits, before: st})
		st = &waits
	case was != nil && was.shown == st: // and nothing else since
		st = was.before
	default:
		return
	}
	g.app.goalState.Store(st)
	g.pin(st)
}

func (g *goalLoop) state(turn int, now string) *ui.GoalState {
	return &ui.GoalState{Goal: g.goal, Check: g.check, Turn: turn, Most: g.most, Began: g.began, Limit: g.usd, Now: now, Past: slices.Clone(g.past)}
}

// turnBegins is for every turn while there is a goal, also one that the user or the end
// of a sub-agent begins.
func (g *goalLoop) turnBegins(ctx context.Context) {
	if g.goal == "" {
		return
	}
	if !g.files.has {
		g.seedFiles(ctx)
	}
	g.app.goesOn.Store(nil) // also when the user has not waited for that time
	if g.checking {
		g.came = "the user wrote before the check ran"
		g.turnOver(g.turns)
		g.checking, g.checkSteps = false, 0
	}
	if !g.cut {
		g.turnBegan, g.turnCost = time.Now(), g.app.LLMRouter.Summary().TotalCostUSD
	}
	g.cut, g.running = false, true
	g.showStatus(cmp.Or(g.now, "the model works on it"))
}

// turnOver notes what came of the turn with this number.
func (g *goalLoop) turnOver(number int) {
	g.running = false
	g.past = append(g.past, ui.GoalTurn{
		Number: number, Took: time.Since(g.turnBegan), Cost: g.app.LLMRouter.Summary().TotalCostUSD - g.turnCost, Came: g.came,
	})
}

// goalPage is what /goal shows.
func (a *app) goalPage() string {
	st, later := a.goalState.Load(), ""
	if st == nil || !st.Ended.IsZero() { // the conversation that is open may have one from before
		if before, err := a.loadGoal(a.sessionID()); err == nil {
			if kept, err := before.state(); err == nil {
				st, later = kept, "; `/goal "+goalResume+"` goes on with it"
			}
		}
	}
	switch {
	case st == nil:
		return "there is no goal\n\n" + goalUsage
	case !st.Ended.IsZero():
		return "there is no goal now, this was the last one" + later + ":\n\n" + st.Page(time.Now())
	}
	return st.Page(time.Now()) + "\n`/goal stop` ends it."
}

// countBegun counts a turn that has begun and did not come to its end: the line above the box names
// it all the while, and it costs what the others do.
func (g *goalLoop) countBegun(how string) {
	switch {
	case g.checking:
		g.came = how
		g.turnOver(g.turns)
		g.checking, g.checkSteps = false, 0
	case g.running:
		g.came = how
		g.turnOver(g.turns + 1)
	}
	if n := len(g.past); n > 0 {
		g.turns = max(g.turns, g.past[n-1].Number)
	}
}

func (g *goalLoop) end(how string) string {
	g.countBegun(how)
	turns, later, dropped := g.turns, "", g.app.goalDropped.Swap(false)
	if g.app.hasGoal(g.sessionID) {
		if dropped || strings.HasPrefix(how, "reached") {
			g.app.forgetKept(keptGoal, g.sessionID)
		} else {
			g.save(how)
			if later = " · /goal resume goes on with it"; g.spentAll() != "" {
				later = " · /goal resume gives it " + ui.Dollars(g.usd) + " more"
			}
		}
	}
	totals, left := "", ""
	if !g.began.IsZero() { // else it is one of an earlier session
		left = g.app.leftHere(g.sessionID, g.since)
		over, spent := g.state(turns, how), g.app.LLMRouter.Summary().TotalCostUSD-g.spent
		over.Ended, over.Spent = time.Now(), func() float64 { return spent }
		g.app.goalState.Store(over)
		h := happened{Kind: diaryGoal, What: g.goal, Why: how, Bad: !strings.HasPrefix(how, "reached")}
		if !h.Bad { // of which /recap may count more, as others went on beside it
			h.Why += fmt.Sprintf(" after %d %s", turns, textutil.Plural(turns, "turn", "turns"))
		}
		g.app.diary.note(h)
		_, totals, _ = strings.Cut(over.Totals(over.Ended), " · ")
		totals = " in " + totals // from its beginning, and /recap says how long it was at work
	}
	g.goal, g.next, g.failed, g.due, g.beside, g.checking, g.checkSteps, g.began = "", "", 0, time.Time{}, false, false, 0, time.Time{}
	g.app.goalEnds.Store(false)
	_ = g.app.LLMRouter.SetGoalCap(0)
	g.app.loopStatus.Store(nil)
	g.app.goesOn.Store(nil)
	g.app.background.teamsChanged("")
	g.pin(nil)
	return fmt.Sprintf("goal %s · %d %s%s%s%s", how, turns, textutil.Plural(turns, "turn", "turns"), totals, later, left)
}

// newGoalLoop is /goal for r.
func newGoalLoop(r *repl) *goalLoop {
	return &goalLoop{
		app: r.app, active: r.active, history: r.session.History, ready: make(chan struct{}, 1), retries: llm.LaterTries, terminal: r.tty.IsTerminal(),
		interrupt: func(ctx context.Context) (context.Context, func()) {
			return withInterruptCancel(ctx, r.opts.InterruptCh)
		},
		pin: func(st *ui.GoalState) {
			r.activity.SetGoal(st)
			r.editor.RefreshFooter()
			r.opts.Background.goalMoved()
		},
		tell: r.opts.Background.says,
		say: func(line string) {
			r.renderer.Info(line)
			r.renderer.BlankLine()
		},
	}
}
