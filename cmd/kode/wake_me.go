package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	wakeToolName = "wake_me"
	shortestWake = time.Minute
)

// laterWake is the wakeSource of a turn that the model has asked for with wake_me: at a
// time, or as soon as a command in the background prints a line. Until then the session
// waits as it does for the user, and nothing is spent. There is one at a time.
type laterWake struct {
	app   *app
	pace  *pace
	ready chan struct{}

	mu  sync.Mutex // a tool sets it during a turn
	set *setWake   // nil without one
}

// setWake is what the model waits for.
type setWake struct {
	why, session string
	id, pattern  string    // of a command in the background, "" for the time alone
	soonest, due time.Time // a line wakes from soonest on
	cancel       context.CancelFunc
	over         bool
	found        string // the line
	before       bool   // an earlier process has set it
}

// savedWake is a wake on disk until it is over.
type savedWake struct {
	Why     string    `json:"why"`
	Due     time.Time `json:"due"`
	ID      string    `json:"id,omitempty"`
	Pattern string    `json:"pattern,omitempty"`
}

func newLaterWake(a *app, p *pace) *laterWake {
	return &laterWake{app: a, pace: p, ready: make(chan struct{}, 1)}
}

// Ready implements wakeSource.
func (l *laterWake) Ready() <-chan struct{} { return l.ready }

// Take implements wakeSource.
func (l *laterWake) Take() (sentLine, bool) {
	l.mu.Lock()
	w := l.set
	due := w != nil && w.over
	l.mu.Unlock()
	if !due {
		return sentLine{}, false
	}
	if w.session != l.app.sessionID() {
		l.leave() // it is for who opens that one again
		return sentLine{}, false
	}
	if l.end() == nil {
		return sentLine{}, false // the user was faster
	}
	said, text := w.says()
	l.app.notice(said)
	l.pace.woke(text)
	return sentLine{text: ui.ContextBlock("background_task", text), fromTeam: true}, true
}

// says is what the user and the model are told when it is over.
func (w *setWake) says() (said, text string) {
	const news = "\nThis is news from kode, not a message from the user. Look at it now. If it is not over, set wake_me again."
	switch {
	case w.found != "":
		return w.id + " printed what was waited for: " + w.why,
			fmt.Sprintf("%s has printed what you watch for with wake_me (%s). You wait for: %s%s\n<untrusted_process_output id=%q>\n%s\n</untrusted_process_output>",
				w.id, w.pattern, w.why, news, w.id, w.found)
	case w.before && w.id != "":
		return w.id + " has ended with the kode that ran it: " + w.why,
			"The process of kode was started again, and " + w.id + ", which you watch with wake_me (" + w.pattern + "), has ended with the one before. You wait for: " + w.why +
				news + " Start the command again if you still need it, or look another way."
	case w.before:
		return "looks again: " + w.why, "The time that you set with wake_me has come. Since then the process of kode was started again, and what ran in the background has ended with the one before. You wait for: " + w.why + news
	}
	return "looks again: " + w.why, "The time that you set with wake_me has come. You wait for: " + w.why + news
}

// begin waits for w beside the session, instead of what was set before.
func (l *laterWake) begin(ctx context.Context, w *setWake, line *regexp.Regexp) (before string) {
	ctx, w.cancel = context.WithCancel(context.WithoutCancel(ctx)) // it outlives the turn
	before = l.drop()
	l.mu.Lock()
	l.set = w
	l.mu.Unlock()
	l.app.keep(keptWake, w.session, savedWake{Why: w.why, Due: w.due, ID: w.id, Pattern: w.pattern})
	status := "looks again at " + w.due.Local().Format("15:04")
	l.app.looksAgain.Store(&status)
	l.app.background.teamsChanged("")
	found := make(chan string, 1)
	if line != nil {
		go func() {
			defer crash.Recover()
			found <- l.app.Tools.AwaitLine(ctx, w.id, line)
		}()
	}
	go func() {
		defer crash.Recover()
		l.wait(ctx, w, found)
	}()
	return before
}

// takeUp goes on with the wake that a process before has left of the conversation that is open
// now. Whoever calls it has made sure that no other process has that one.
func (l *laterWake) takeUp(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	now := l.set
	l.mu.Unlock()
	if now != nil {
		if now.session == sessionID {
			return
		}
		l.leave() // that conversation is left
	}
	var s savedWake
	if !l.app.kept(keptWake, sessionID, &s) || s.Why == "" {
		return
	}
	w := &setWake{why: s.Why, session: sessionID, id: s.ID, pattern: s.Pattern, due: s.Due, before: true}
	if w.id != "" { // nobody prints that line any more
		w.due = l.pace.now()
	}
	l.begin(ctx, w, nil)
}

// wait ends when w is due, or its line has come. The timer of a deadline stands still while
// the computer sleeps, so the clock is looked at.
func (l *laterWake) wait(ctx context.Context, w *setWake, found <-chan string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	line := ""
	for ctx.Err() == nil { // one that was replaced wakes nobody
		if now := l.pace.now().Round(0); now.Before(w.due) && (line == "" || now.Before(w.soonest)) {
			select {
			case <-ctx.Done():
				return
			case line = <-found:
			case <-tick.C:
			}
			continue
		}
		l.mu.Lock()
		w.over, w.found = true, line
		current := l.set == w
		l.mu.Unlock()
		if !current {
			return // another one took its place in this very moment, and must not be looked for too soon
		}
		select {
		case l.ready <- struct{}{}:
		default:
		}
		return
	}
}

// drop ends the wait for good and says what was waited for, or "" when nothing was.
func (l *laterWake) drop() string {
	if l == nil {
		return ""
	}
	w := l.end()
	if w == nil {
		return ""
	}
	l.app.background.teamsChanged("")
	return w.why
}

// end forgets the wake on the disk first, or takeUp would find it. It returns nil without one.
func (l *laterWake) end() *setWake {
	l.mu.Lock()
	w := l.set
	l.mu.Unlock()
	if w != nil {
		l.app.forgetKept(keptWake, w.session)
	}
	return l.stop()
}

// leave ends the wait in this process alone. It goes on when its conversation is opened again.
func (l *laterWake) leave() {
	if l != nil && l.stop() != nil {
		l.app.background.teamsChanged("")
	}
}

func (l *laterWake) stop() *setWake {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.set
	if w != nil {
		w.cancel()
		l.set = nil
		l.app.looksAgain.Store(nil)
	}
	return w
}

// ended forgets a line of a command that has ended, which the model hears of anyway.
func (l *laterWake) ended(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	watched := l.set != nil && l.set.id == id
	l.mu.Unlock()
	if watched {
		l.drop()
	}
}

// describe says what is waited for, or "".
func (l *laterWake) describe() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.set == nil {
		return ""
	}
	return "looks again at " + l.set.due.Local().Format("15:04") + ": " + oneLine(l.set.why)
}

// wakeTool is wake_me.
type wakeTool struct{ app *app }

func (wakeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: wakeToolName,
		Description: `Have your next turn begin by itself while you wait for something, such as a build, a deployment, a download or a server that starts. Set it, say in one sentence what you wait for, and end your turn: nothing is spent meanwhile, and the user can go on writing.
It wakes you once, at the time or as soon as a line comes, whichever is first; a new call replaces it. The end of a command in the background wakes you without it. When the user wants the same thing done again and again, take start_mode with loop.`,
		Parameters: json.RawMessage(`{"type":"object","properties":{` +
			`"after_seconds":{"type":"integer","description":"60 to 3600: when it pays to look again. With pattern, the longest that you wait for the line."},` +
			`"reason":{"type":"string","description":"What you wait for and what you will look at. The user sees it, and you read it when you wake."},` +
			`"id":{"type":"string","description":"With pattern: a command in the background, such as bg_1"},` +
			`"pattern":{"type":"string","description":"Go RE2 expression. A line of its output that matches wakes you at once; name failure as well as success, such as ready|error|panic"}` +
			`},"required":["after_seconds","reason"]}`),
	}
}

func (wakeTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var in struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &in) // Execute says what is wrong with it
	return tools.RiskReadOnly, strings.TrimSuffix("wake_me: "+ui.ClipOneLine(in.Reason, 72), ": ")
}

func (t wakeTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	refuse := func(why string) (tools.CallOutput, error) {
		return tools.CallOutput{Content: "wake_me: " + why, Summary: "not set", IsError: true}, nil
	}
	var in struct {
		After   float64 `json:"after_seconds"`
		Reason  string  `json:"reason"`
		ID      string  `json:"id"`
		Pattern string  `json:"pattern"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return refuse("the arguments cannot be read: " + err.Error())
	}
	later := t.app.later
	switch {
	case later == nil || tools.AgentFromContext(ctx, nil, nil).IsSubagent:
		return refuse("only the main agent is woken; wait with bash_output and wait_seconds")
	case strings.TrimSpace(in.Reason) == "" || in.After <= 0:
		return refuse("after_seconds and a reason are needed")
	case (in.ID == "") != (in.Pattern == ""):
		return refuse("a line is watched for with both id and pattern. The end of a command wakes you without them")
	}
	var line *regexp.Regexp
	if in.Pattern != "" {
		var err error
		if line, err = regexp.Compile(in.Pattern); err != nil {
			return refuse("the pattern cannot be read: " + err.Error())
		}
		if c, known := t.app.Tools.GetBackground(in.ID); !known {
			return refuse("there is no command " + ui.ClipOneLine(in.ID, 40) + " in the background")
		} else if !c.Running {
			return refuse(in.ID + " has ended; read what it printed with bash_output")
		}
	}
	now := later.pace.now()
	w := &setWake{why: oneLineMax(in.Reason, 300), session: t.app.sessionID(), id: in.ID, pattern: in.Pattern}
	after := min(max(time.Duration(in.After)*time.Second, shortestWake), longestWake)
	gap := later.pace.gap()
	w.soonest, w.due = now.Add(gap), now.Add(max(after, gap))
	before := later.begin(ctx, w, line)

	at := w.due.Format("15:04")
	said := "You are woken at " + at + ", in " + plainDuration(w.due.Sub(now).Round(time.Second))
	short := at
	if line != nil {
		said += ", or as soon as " + in.ID + " prints a line that matches"
		short += ", or a line of " + in.ID
	}
	if gap > after {
		said += ". That is later than you asked for, as your last turns saw nothing new; tell the user if something is stuck"
	}
	if before != "" {
		said += ". What you waited for before is dropped: " + before
	}
	return tools.CallOutput{Content: said + ". End your turn now.", Summary: cmp.Or(short, "set")}, nil
}
