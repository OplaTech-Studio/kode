package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/terminal"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What is typed into a program can be a command, as when the program is a shell, and kode
// cannot know what a program makes of it. So nothing here guesses that something is harmless:
// where a command would be asked about, every input is, and a rule of the user that kode
// cannot rule out is asked about in every mode.

// maxTypedKept bounds what is remembered of what was typed.
const maxTypedKept = 64 << 10

// typedText is what was typed into a program, enter as a line break.
type typedText struct {
	text string
	// unsure says that the line that is not ended yet may be another one than text has:
	// after a key that moves in it, or an answer of the terminal that got into it.
	unsure bool
	cut    bool // the begin of it is not kept any more, and nothing is sure from then on
}

func isKey(key string, names ...string) bool {
	return slices.Contains(names, strings.ToLower(strings.TrimSpace(key)))
}

func isEsc(key string) bool { return isKey(key, "esc", "escape", "ctrl+[") }

func isEnter(key string) bool { return isKey(key, "enter", "ctrl+m", "ctrl+j") }

// next is what text and keys add, and what stands after them.
func (t typedText) next(text string, keys []string) (now agent.Typed, after typedText) {
	// A shell completes a word at a tab.
	now = agent.Typed{Before: t.text, New: text, Unsure: t.unsure || t.cut || strings.Contains(text, "\t")}
	last := text[strings.LastIndexByte(text, '\n')+1:]
	unsure := t.unsure && len(last) == len(text) || strings.Contains(last, "\t")
	for _, key := range keys {
		plain := strings.TrimSpace(key)
		switch r, n := utf8.DecodeRuneInString(plain); {
		case isEnter(key):
			now.New += "\n"
			unsure = false
		case isKey(key, "space"):
			now.New += " "
		case n > 0 && n == len(plain) && unicode.IsPrint(r):
			now.New += plain
		case !unsure && isKey(key, "ctrl+c", "ctrl+d", "ctrl+z", "ctrl+l") && endsLine(t.text+now.New):
			// There is nothing on the line that it could change.
		default:
			now.Unsure, unsure = true, true
		}
	}
	all := t.text + now.New
	return now, typedText{text: textutil.TailUTF8(all, maxTypedKept), unsure: unsure, cut: t.cut || len(all) > maxTypedKept}
}

func endsLine(text string) bool { return text == "" || strings.HasSuffix(text, "\n") }

// typing is what text and keys add to what was typed before.
func (s *terminalSession) typing(text string, keys []string) agent.Typed {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, _ := s.typed.next(text, keys)
	return now
}

// remember keeps what is typed.
func (s *terminalSession) remember(text string, keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, s.typed = s.typed.next(text, keys)
}

// mixed says that something else than the agent has typed.
func (s *terminalSession) mixed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.typed.unsure = true
}

// trust is what a person wants no more questions about in one terminal.
type trust int

const (
	trustTyping trust = iota + 1 // what is typed, as long as no rule may be meant
	trustUnsure                  // that, and what kode cannot tell from what a rule is about
)

func (s *terminalSession) trusts(what trust) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trusted >= what
}

// atCursor is the line of v that the cursor is in, with all rows that it takes.
func (s *terminalSession) atCursor(v terminal.View) string {
	if v.Row == 0 {
		return ""
	}
	runsOn := func(row int) bool { return uniseg.StringWidth(v.Lines[row]) >= s.cols-1 } // a wide character may not have fitted
	first, last := v.Row-1, v.Row-1
	for first > 0 && runsOn(first-1) {
		first--
	}
	for last < len(v.Lines)-1 && runsOn(last) {
		last++
	}
	return strings.Join(v.Lines[first:last+1], "")
}

// asked is what a program waits for an answer to: the line that the cursor is in, where that stands among
// all that the program has written, and what was typed into it.
type asked struct {
	row   string
	line  int
	typed typedText
}

func (s *terminalSession) asks() asked {
	v := s.screen.View(0)
	s.mu.Lock()
	defer s.mu.Unlock()
	return asked{row: strings.TrimSpace(s.atCursor(v)), line: v.From + len(v.Scrolled) + v.Row, typed: s.typed}
}

// drawsElsewhere is how often stillAsks looks at the screen.
const drawsElsewhere = 10

// stillAsks reports whether the program waits for an answer to was: a yes that took its time is none to
// what it has gone on to ask. One that draws elsewhere on the screen has the cursor there for a moment.
func (s *terminalSession) stillAsks(ctx context.Context, was asked) bool {
	for range drawsElsewhere {
		if s.asks() == was {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(terminalStill / 10):
		}
	}
	return false
}

// onlyMoves reports whether a call only moves about on the screen or breaks something off.
func onlyMoves(args terminalTypeArgs) bool {
	return args.Text == "" && !slices.ContainsFunc(args.Keys, func(k string) bool { return !terminal.Moves(k) })
}

// rules is what the rules of the user say about what a call types.
func (t *terminalTypeTool) rules(ctx context.Context, auth *agent.Authorizer, e *backgroundEntry, args terminalTypeArgs) agent.ShellPlan {
	if onlyMoves(args) {
		return agent.ShellPlan{Decision: agent.DecisionAllow}
	}
	typed := e.term.typing(args.Text, args.Keys)
	if t.state.contained(auth) && e.policy != nil {
		typed.Hidden, typed.Open = t.hides(ctx, auth, e.policy)
	}
	return auth.EvaluateTyped(typed)
}

// hides reports whether policy keeps a program from all that deny_paths forbids by now, and
// names the first that it does not. The program got its sandbox when it began.
func (t *terminalTypeTool) hides(ctx context.Context, auth *agent.Authorizer, policy *sandbox.Policy) (all bool, open string) {
	places, err := t.state.denied.find(ctx, auth)
	if err != nil {
		return false, "a file"
	}
	for _, p := range places {
		if !slices.Contains(policy.DenyReadPaths, p) {
			return false, p
		}
	}
	return true, ""
}

// mayType asks about what is typed. denied is what the model reads when it may not.
func (t *terminalTypeTool) mayType(ctx context.Context, e *backgroundEntry, args terminalTypeArgs) (denied *CallOutput, err error) {
	ac := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	asks := e.term.asks()
	reason, always := "", trustTyping
	plan := t.rules(ctx, ac.Authorizer, e, args)
	copied, err := t.state.gitTells(ctx, ac.Authorizer, plan.GitLooks)
	if err != nil {
		return nil, err
	}
	if hook := hookForceAskFromContext(ctx); hook != "" {
		reason, always = HookAskReason(hook, ""), 0
	} else if copied != "" && plan.Decision != agent.DecisionDeny {
		reason, always = copied, 0
	} else if plan.Unsure && e.term.trusts(trustUnsure) {
		return nil, nil
	} else if plan.Decision != agent.DecisionAllow {
		reason, always = plan.Reason, 0
		if plan.Unsure {
			always = trustUnsure
		}
	}
	if reason == "" && t.free(ac.Authorizer, e, args) {
		return nil, nil
	}
	if !ui.CanAsk(ctx, t.state.approver) {
		return &CallOutput{Content: "typing into this program needs a yes, and nobody can give it here", Summary: "approval required", IsError: true}, nil
	}
	program := ui.ClipOneLine(e.command, 60)
	prompt := ui.ShellPrompt{
		AgentName: ac.Name, IsSubagent: ac.IsSubagent, Command: typedLabel(args.Text, args.Keys), Into: program,
		Outside: e.term.outside, Unheld: e.policy == nil, Reason: reason,
	}
	// What it answers, and all that enter runs: that may have been typed before, or have come from a history.
	if asks.row != "" {
		prompt.Command += "\n# the line on the screen before that:\n" + asks.row
	}
	if reason == "" {
		prompt.Reason = "it goes to the program `" + program + "` in a terminal"
	}
	if always != 0 {
		prompt.CanPersistPrefix, prompt.PersistPrefixes = true, []string{e.command}
		prompt.GrantScope = "what kode types into it until it ends"
		if always == trustUnsure {
			prompt.GrantScope += ", also where it cannot tell"
		}
		prompt.Recheck = func() bool { return e.term.trusts(always) }
	}
	if !t.state.sandboxStatus.Available && !ac.Authorizer.SandboxOff() {
		prompt.Reason += "; OS sandbox unavailable: the program runs unsandboxed"
	}
	t.state.hooks.NotifyApprovalNeeded(ctx, "terminal_type requires approval: "+typedLabel(args.Text, args.Keys))
	res, err := t.state.approver.ApproveShell(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("terminal_type: approval: %w", err)
	}
	if e.term.outside && !res.ByPerson {
		res.Approved = false
	}
	if now := t.rules(ctx, ac.Authorizer, e, args); !res.ByPerson && now.Decision != agent.DecisionAllow && now.Reason != plan.Reason {
		return &CallOutput{Content: "nothing was typed: the rules have changed while this was being decided. Try it again", Summary: "denied", IsError: true}, nil
	}
	if !res.Approved {
		msg := "nothing was typed, as it was not approved"
		if res.Feedback != "" {
			msg += "; feedback: " + res.Feedback
		}
		return &CallOutput{Content: msg, Summary: "rejected", IsError: true, UserRejected: true, Feedback: res.Feedback}, nil
	}
	if !e.term.stillAsks(ctx, asks) {
		out := e.look(true)
		out.Content, out.Summary, out.IsError = "nothing was typed: the program asks something else by now. Look what it is, and decide again\n"+out.Content, "not typed", true
		return &out, nil
	}
	if res.Choice == ui.ChoicePersist && res.ByPerson && prompt.CanPersistPrefix {
		e.term.mu.Lock()
		e.term.trusted = max(e.term.trusted, always)
		e.term.mu.Unlock()
	}
	return nil, nil
}

// free reports whether nobody is asked about what no rule may be about: when it only moves
// about, when the mode asks nobody, when the sandbox holds the program in auto mode, and when
// a person has said so for this terminal.
func (t *terminalTypeTool) free(auth *agent.Authorizer, e *backgroundEntry, args terminalTypeArgs) bool {
	held := t.state.contained(auth) && e.policy != nil && !e.policy.AllowNetwork
	return onlyMoves(args) || auth.Bypasses() || e.term.trusts(trustTyping) || auth.Mode() == agent.ModeAuto && held
}

var errProgramBusy = errors.New("the program does not read what is typed")
