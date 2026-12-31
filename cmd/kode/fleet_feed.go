package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// entriesOf is a conversation as another screen shows it: what the user wrote, what the model
// answered, and one step for each tool call. label names a call as the terminal does.
func entriesOf(history []llm.Message, clean *eventScrubber, label func(name, args string) string) []fleet.Entry {
	failed := map[string]bool{}
	for _, m := range history {
		if m.Role == llm.RoleTool && m.IsError {
			failed[m.ToolCallID] = true
		}
	}
	var out []fleet.Entry
	for i, m := range history {
		if i == 1 && strings.HasPrefix(history[0].Content, ui.CheckpointHeader) {
			continue // the answer to it is kode's, too
		}
		switch m.Role {
		case llm.RoleUser:
			out = append(out, userEntries(m, clean)...)
		case llm.RoleAssistant:
			text, cut := strings.CutSuffix(strings.TrimSpace(strings.ReplaceAll(m.Content, "\r\n", "\n")), agent.InterruptedNote)
			if text = strings.TrimSpace(text); text != "" {
				out = append(out, fleet.Entry{Kind: fleet.EntryText, Text: clean.CleanModelText(text)})
			}
			if cut {
				out = append(out, stoppedHere)
			}
			for _, call := range m.ToolCalls {
				out = append(out, stepEntry(label(call.Name, call.Arguments), clean, map[bool]string{true: fleet.StepFailed}[failed[call.ID]]))
			}
		}
	}
	return out
}

// stoppedHere stands where a turn was cut off, and summarized where the conversation was
// compacted: for the model it begins there.
var (
	stoppedHere = fleet.Entry{Kind: fleet.EntryNote, Text: "Stopped here."}
	summarized  = fleet.Entry{Kind: fleet.EntryNote, Text: "What came before was summarized for the model."}
)

// maxKept bounds the entries from before a summary that a session goes on to show.
const maxKept = 20000

// afterSummary puts what a screen showed before a summary in front of now, which begins with
// one. The last messages are often left as they were, and stand behind it then.
func afterSummary(before, now []fleet.Entry) []fleet.Entry {
	same := min(len(before), len(now)-1)
	for same > 0 && !slices.Equal(before[len(before)-same:], now[1:1+same]) {
		same--
	}
	before = before[:len(before)-same]
	return slices.Concat(before[max(0, len(before)-maxKept):], now)
}

func userEntries(m llm.Message, clean *eventScrubber) []fleet.Entry {
	if strings.HasPrefix(m.Content, ui.CheckpointHeader) {
		return []fleet.Entry{summarized}
	}
	if ui.SaidByKode(m.Content) {
		return nil
	}
	var out []fleet.Entry
	runs, rest := ui.SplitBashContext(m.Content)
	for _, run := range runs {
		out = append(out, fleet.Entry{Kind: fleet.EntryStep, What: "You ran", How: clean.Clean(oneLine(run.Command))})
	}
	if text := strings.TrimSpace(strings.ReplaceAll(ui.TypedText(rest), "\r\n", "\n")); text != "" || len(m.Images) > 0 {
		out = append(out, fleet.Entry{Kind: fleet.EntryMe, Text: clean.CleanModelText(text), Images: len(m.Images)})
	}
	return out
}

func stepEntry(label string, clean *eventScrubber, state string) fleet.Entry {
	what, how := ui.ToolDone(label)
	return fleet.Entry{Kind: fleet.EntryStep, What: what, How: clean.Clean(how), State: state}
}

// sessionStatus is how a session stands, for a screen that watches it.
type sessionStatus struct {
	State   fleet.State `json:"state"`
	Waiting string      `json:"waiting,omitempty"`
	Summary string      `json:"summary"`
	Mode    string      `json:"mode"`
	InTurn  bool        `json:"inTurn"`
	Since   int64       `json:"since,omitempty"` // when the turn began, in milliseconds
}

// liveTalk keeps the feed of a session: the conversation as it is saved, and behind it what the
// step under way has brought so far. The methods do nothing on nil.
type liveTalk struct {
	feed  *fleet.Feed
	clean *eventScrubber
	label func(name, args string) string

	mu      sync.Mutex
	base    []fleet.Entry
	summary string          // that the conversation begins with now
	kept    []fleet.Entry   // from before it
	text    strings.Builder // that the model has written in this step
	calls   []liveCall
	fail    string
	due     bool // tell runs soon
}

// tellEvery is how often what the model writes is passed on.
const tellEvery = 40 * time.Millisecond

type liveCall struct {
	id    string
	entry fleet.Entry
}

// saved takes the conversation as it is, in the place of what came piece by piece.
func (l *liveTalk) saved(history []llm.Message) {
	if l == nil {
		return
	}
	base, summary := entriesOf(history, l.clean, l.label), ""
	if len(base) > 0 && base[0] == summarized {
		summary = history[0].Content
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if summary != l.summary {
		if l.kept = nil; summary != "" {
			all := afterSummary(l.base, base)
			l.kept = all[:len(all)-len(base)]
		}
		l.summary = summary
	}
	l.base = slices.Concat(l.kept, base)
	l.text.Reset()
	l.calls = nil
	l.tell()
}

// failed says why the turn broke off, "" that it has not.
func (l *liveTalk) failed(why string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = why
	l.tell()
}

// tell brings the feed up to date. l.mu is held.
func (l *liveTalk) tell() {
	all := l.base[:len(l.base):len(l.base)]
	if text := strings.TrimSpace(l.text.String()); text != "" {
		all = append(all, fleet.Entry{Kind: fleet.EntryText, Text: l.clean.CleanModelText(text)})
	}
	for _, c := range l.calls {
		all = append(all, c.entry)
	}
	if l.fail != "" {
		if n := len(all); n > 0 && all[n-1] == stoppedHere {
			all = all[: n-1 : n-1] // the reason says it too
		}
		all = append(all, fleet.Entry{Kind: fleet.EntryFail, Text: l.fail})
	}
	l.feed.Sync(all)
}

// watch has the hooks of a turn tell the feed what happens. history is the conversation so far.
func (l *liveTalk) watch(hooks *agent.TurnHooks, history func() []llm.Message) {
	if l == nil {
		return
	}
	step, delta, start, done := hooks.OnStepStart, hooks.OnStreamDelta, hooks.OnToolStart, hooks.OnToolDone
	hooks.OnStepStart = func(n int) {
		l.saved(history()) // with what the user sent into the turn, and without a cut answer
		if step != nil {
			step(n)
		}
	}
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if ev.TextDelta != "" {
			l.wrote(ev.TextDelta)
		}
		return delta(ev)
	}
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		l.call(ev, fleet.StepRuns)
		start(ev)
	}
	hooks.OnToolDone = func(ev agent.ToolEvent, res agent.ToolResult) {
		l.call(ev, map[bool]string{true: fleet.StepFailed}[res.IsError])
		if done != nil {
			done(ev, res)
		}
	}
}

// wrote takes a piece of the answer. All of it is cleaned each time it is passed on, as a secret
// may come in two pieces, so that is not done for each of them.
func (l *liveTalk) wrote(piece string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text.WriteString(piece)
	if l.due {
		return
	}
	l.due = true
	time.AfterFunc(tellEvery, func() {
		defer crash.Recover()
		l.mu.Lock()
		defer l.mu.Unlock()
		l.due = false
		l.tell()
	})
}

// call notes a tool call of the main agent; those of sub-agents are theirs.
func (l *liveTalk) call(ev agent.ToolEvent, state string) {
	if ev.AgentName != "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := stepEntry(l.label(ev.ToolName, ev.Arguments), l.clean, state)
	for i := range l.calls {
		if l.calls[i].id == ev.CallID {
			l.calls[i].entry = entry
			l.tell()
			return
		}
	}
	l.calls = append(l.calls, liveCall{id: ev.CallID, entry: entry})
	l.tell()
}

// showStatus tells the feed how the session stands. b.mu is not held.
func (b *bgSession) showStatus(r fleet.Report) {
	if b.host == nil || b.repl == nil {
		return
	}
	b.mu.Lock()
	switch {
	case !r.InTurn:
		b.turnBegan = time.Time{}
	case b.turnBegan.IsZero():
		b.turnBegan = time.Now()
	}
	st := sessionStatus{State: r.State, Waiting: r.Waiting, Summary: r.Summary, InTurn: r.InTurn, Mode: string(b.repl.app.Authorizer.Mode())}
	if !b.turnBegan.IsZero() {
		st.Since = b.turnBegan.UnixMilli()
	}
	b.mu.Unlock()
	b.host.Feed.SetStatus(st)
}

// showTurnEnd shows the conversation as the turn has left it.
func (b *bgSession) showTurnEnd(err error) {
	why := ""
	if err != nil && !endsQuietly(err) {
		why = b.line(ui.FormatError(err.Error()))
	}
	b.talk.saved(b.repl.session.History())
	b.talk.failed(why)
}

// endsQuietly reports whether the user themselves ended the turn.
func endsQuietly(err error) bool {
	return errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled)
}
