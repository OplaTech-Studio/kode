package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// NobodyAnswered goes to the model instead of an answer. A refusal with a text
// lets the turn go on.
const NobodyAnswered = "nobody answered, so this is refused: the user is away. Do not ask for it again. " +
	"Go on another way or leave that part out, and say so in your final answer"

// Declined is what the screen says of a call that was refused with note. What kode tells
// the model when nobody was there is not for the user.
func Declined(note string) string {
	switch note = strings.TrimSpace(note); note {
	case "":
		return "Declined"
	case NobodyAnswered:
		return "Declined: nobody answered in time"
	}
	return "Declined: " + flatten(FailureReason(note))
}

// ShellCommandKind is the Kind of a Request for a command.
const ShellCommandKind = "shell command"

// Request is something that the model wants to do and that is not simply
// allowed, as a judge reads it.
type Request struct {
	Agent  string // "" or "main" for the main agent
	Kind   string // such as "shell command"
	Action string
	Reason string // of the policy, for asking
	Person bool   // only a person can allow it
	Unheld bool   // no sandbox will hold the command
	How    string // what a command does not say itself: whether it runs in a terminal, or beside the agent
	Plain  bool   // a command that runs in front of the agent, without a terminal and not outside the sandbox
	Online bool   // the command gets the network
	Writes string // what goes into a file: for the judge alone, and never written down, as it may be a key
}

// Request is what a judge reads of the prompt.
func (r WebPrompt) Request() Request {
	return Request{Agent: r.AgentName, Kind: "web request by " + r.Tool, Action: r.URL + " (" + r.Domain + ")", Reason: r.Reason}
}

// Request is what a judge reads of the prompt.
func (r ExternalReadPrompt) Request() Request {
	why := "the file is outside the project"
	if r.Secret {
		why = "the file lies where the home of the user has credentials or private data"
	}
	return Request{Agent: r.AgentName, Kind: "read of a file", Action: r.TargetPath, Reason: "critical in auto mode: " + why}
}

// Request is what a judge reads of the prompt: of the content only what is new, as the rest
// may be a key, and a judge another provider.
func (r EditPrompt) Request() Request {
	req := Request{Agent: r.AgentName, Kind: "change of a file", Action: r.Operation + " " + r.Path, Reason: "critical in auto mode: " + r.Secret, Person: r.EveryMode}
	if r.NewPath != "" { // the content stays the same
		req.Action += " to " + r.NewPath
		return req
	}
	var b strings.Builder
	for _, f := range r.fileDiffs() {
		b.WriteString("new in " + f.Path + ":\n")
		for _, l := range changedLines(f.OldContent, f.NewContent) {
			if l.kind == diffInsert {
				b.WriteString(l.text + "\n")
			}
		}
	}
	req.Writes = b.String()
	return req
}

// Request is what a judge reads of the prompt.
func (r MCPToolPrompt) Request() Request {
	return Request{Agent: r.AgentName, Kind: "tool of the MCP server " + r.Server, Action: r.RawTool + " " + r.Arguments, Reason: r.Reason}
}

// settled has the judge decide about req, if there is one, and otherwise the user, whom ask asks. left
// says why the judge did not, if it should have. When neither answers, as the provider is away and the
// user asleep, the judge is asked again until it does: the work would stand still for its next step
// anyway, and who reads in the morning that it was refused for that has lost a night.
func (p *Prompter) settled(ctx context.Context, req Request, ask func(left ApprovalResult) (ApprovalResult, error)) (ApprovalResult, error) {
	over := func() { /* nothing is waited for yet */ }
	defer func() { over() }()
	for {
		var left ApprovalResult
		if p.judge != nil {
			res, ok := p.judge(ctx, req)
			if ok {
				return res, nil
			}
			left = res
		}
		res, err := ask(left)
		switch {
		case err != nil || res.Feedback != NobodyAnswered:
			return res, err
		case !left.Later || p.judgeAgain == nil:
			if p.unanswered != nil {
				p.unanswered(ctx, req)
			}
			return res, nil
		}
		next, err := p.judgeAgain(ctx)
		over() // not before the next has begun, as it is one wait
		if over = next; err != nil {
			return ApprovalResult{Choice: ChoiceNo}, err
		}
	}
}

// attention knows whether somebody is at the keyboard.
type attention struct {
	mu sync.Mutex
	// away is set by a question that nobody answered, until a key is typed.
	away bool
	// giveUp ends the open question after wait without a key, if it has a limit.
	giveUp *time.Timer
	wait   time.Duration
}

// typed is called for every key and every move of the mouse.
func (a *attention) typed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.away = false
	if a.giveUp != nil {
		a.giveUp.Reset(a.wait)
	}
}

// SomebodyIsThere is for a sign of the user that is no key here, such as a message from another device.
func (e *Editor) SomebodyIsThere() { e.quiet.attention.typed() }

// waitPoked waits for a new key and reports whether a poke came first.
func (e *Editor) waitPoked() bool {
	if e.paste.marker > 0 {
		return false // the rest of a paste has its own way to wait
	}
	e.src.pokable = true
	defer func() { e.src.pokable = false }()
	_, err := e.bufIn.Peek(1)
	return errors.Is(err, errPoked)
}

// readTyped is readKey for a terminal where each key shows that somebody is
// there. A poke gives an empty text, which means nothing.
func (e *Editor) readTyped() (inputEvent, error) {
	if e.waitPoked() {
		return inputEvent{kind: keyText}, nil
	}
	if err := e.src.canceled(); err != nil {
		return inputEvent{}, err
	}
	for {
		ev, err := e.readKey()
		if err == nil && ev.kind == keyMouse && ev.mouse.move {
			e.screen.hover(ev.mouse.x, ev.mouse.y) // a hand on the mouse does not answer
			continue
		}
		if err == nil {
			e.quiet.attention.typed()
		}
		return ev, err
	}
}

func (a *attention) isAway() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.away
}

// watch calls stop once wait has passed without a key, until the func it
// returns is called.
func (a *attention) watch(wait time.Duration, stop func()) (done func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.wait = wait
	a.giveUp = time.AfterFunc(wait, func() {
		a.mu.Lock()
		a.away = true
		a.mu.Unlock()
		stop()
	})
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.giveUp.Stop()
		a.giveUp = nil
	}
}

// attended runs ask, which shows a question of the model, and reports whether
// nobody touched a key for so long as wait; 0 is no limit. While the user is away it is not shown at all, so
// that a task that runs for hours does not stop at each of them.
func (p *Prompter) attended(ctx context.Context, wait time.Duration, ask func(ctx context.Context) error) (nobody bool, err error) {
	if wait <= 0 {
		return false, ask(ctx)
	}
	if p.editor.quiet.attention.isAway() {
		return true, ctx.Err()
	}
	asking, stop := context.WithCancel(ctx)
	defer stop()
	defer p.editor.quiet.attention.watch(wait, stop)()
	if err = ask(asking); err != nil && ctx.Err() == nil && asking.Err() != nil {
		return true, nil
	}
	return false, err
}

// trustAtWork is trust for a question that comes in the middle of a turn, where nobody may
// be there to answer: it does not hold up the work for ever.
func (p *Prompter) trustAtWork(ctx context.Context, d *approvalDialog) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Choice: ChoiceNo}, nil
	}
	defer p.begin("")()
	d.options = yesNoOptions()
	return p.decide(ctx, d)
}

// patience is how long a question waits for an answer, or 0 for ever.
func (p *Prompter) patience(ctx context.Context) time.Duration {
	if p.wait == nil {
		return 0
	}
	return p.wait(ctx)
}

// ReadRefusal is the error of ApproveExternalRead for a read that nobody at the
// keyboard refused. It says to the model why, and the turn goes on.
type ReadRefusal string

func (r ReadRefusal) Error() string { return string(r) }
