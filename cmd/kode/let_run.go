package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// letCommandMost is how long a command may be that the user can let run after all: all of it has
	// to be read.
	letCommandMost = 2 << 10
	letTimeout     = 10 * time.Minute
	letShown       = 1 << 10 // of the end of what it printed, for the user
)

// byModel is who refused what the second model did not allow. What nobody answered has no such name.
const byModel = "the second model"

// refused notes what was not allowed as the second model said no, or as nobody answered. The question
// itself is kept only where a yes of the user can be one to what they see: it is about a plain command
// in the directory of the session, all of which can be read and looks like what it is.
func (a *app) refused(root string, req ui.Request, by, why string) {
	h := happened{Kind: diaryRefused, What: req.Action, Why: why, By: by}
	if req.Kind == ui.ShellCommandKind && req.Plain && root == a.Workspace.WorktreeRoot && len(req.Action) <= letCommandMost && a.plainToRead(req.Action) &&
		a.scrubber().Clean(req.Reason) == req.Reason { // a hook may name a key in it, and it is written down as it is
		asked := sameQuestion(req)
		h.Asked, h.Sum = &asked, a.sumOf(req.Action)
	}
	a.diary.note(h)
}

// sameQuestion is req without what may differ when kode calls the command for the user.
func sameQuestion(req ui.Request) ui.Request {
	req.Agent, req.Reason = "", strings.TrimPrefix(req.Reason, "critical in auto mode: ")
	return req
}

// letKey holds the question that the user has just answered, in the context of the one call that the
// answer is for.
type letKey struct{}

// letByUser reports whether the user has said yes to exactly req, for the call that ctx is of.
func letByUser(ctx context.Context, req ui.Request) bool {
	yes, _ := ctx.Value(letKey{}).(*ui.Request)
	return yes != nil && *yes == sameQuestion(req)
}

// sumOf is the place that command runs in, with the content of each file that it names.
func (a *app) sumOf(command string) string {
	var files []config.HookScriptDigest
	if a.Tools != nil {
		files = a.Tools.CommandFiles(command)
	}
	raw, err := json.Marshal(struct {
		Root  string
		Files []config.HookScriptDigest
	}{a.Workspace.WorktreeRoot, files})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// plainToRead reports whether text looks on the screen like what it is. Of the letters that are no
// ASCII only those that are one with an accent can stand there: others look like one of these, or like
// a sign of the shell.
func (a *app) plainToRead(text string) bool {
	for _, r := range text {
		if r != '\n' && r != '\t' && (r < ' ' || r > '~') && !accented(r) {
			return false
		}
	}
	return a.scrubber().Clean(text) == text
}

func accented(r rune) bool {
	return r >= 'À' && r <= 'ž' && unicode.IsLetter(r) && !strings.ContainsRune("ıĳĸŀŉ", r) || strings.ContainsRune("ƠơƯư", r) || r >= 'Ạ' && r <= 'ỹ'
}

// mayRunNow says why a command that was refused may not run with the yes of the user either: a rule
// forbids it, or it would not be what was refused.
func (a *app) mayRunNow(h happened) error {
	if plan := a.Authorizer.EvaluateShell(h.Asked.Action); plan.Decision == agent.DecisionDeny {
		return errors.New("your rules do not let it run: " + plan.Reason)
	}
	held := a.SandboxStatus.Available && !a.Authorizer.SandboxOff() && !a.Authorizer.Bypasses()
	const again = ": tell kode to do it again · if that is refused too, you can let it run"
	if held == h.Asked.Unheld {
		return errors.New("the sandbox is not as it was then" + again)
	}
	if h.Sum == a.sumOf(h.Asked.Action) {
		return nil
	}
	var names []string
	if a.Tools != nil {
		for _, file := range a.Tools.CommandFiles(h.Asked.Action) {
			names = append(names, filepath.Base(file.Path))
		}
	}
	switch len(names) {
	case 0:
		return errors.New("what it runs has changed since" + again)
	case 1:
		return errors.New(ui.TermSafe(names[0]) + " has changed since" + again)
	}
	return errors.New("one of " + firstNames(names) + " has changed since" + again)
}

// recapAllow is /recap allow: a command that the second model has refused runs after all, right behind
// the yes and as any other call of the agent, with all rules and hooks and the sandbox. The yes stands
// in for the answer of the second model, to the same question and for this call alone. So none waits
// that could be used for something else than what the user has read.
func (r *repl) recapAllow(ctx context.Context, number string) (slash.Result, error) {
	n, err := strconv.Atoi(strings.TrimSpace(number))
	refused := r.app.story(ctx, true, r.now()).canRun
	switch {
	case err != nil || n < 1 || n > len(refused):
		return slash.Result{}, errors.New("no refused command has this number, see /recap all · " + outsideAgain)
	case slash.IsBeside(ctx) || r.app.Tools == nil:
		return slash.Result{}, errors.New("this works once the turn is over")
	}
	h := refused[n-1].happened
	if err := r.app.mayRunNow(h); err != nil {
		return slash.Result{}, err
	}
	notes := []string{"The second model refused it: " + h.Why, "It was asked because: " + h.Asked.Reason}
	if h.By == "" {
		notes[0] = "It was refused, as " + h.Why + "."
	}
	no := "it stays refused"
	for _, ran := range slices.Backward(r.app.story(ctx, true, r.now()).happened) {
		if before := map[string]string{diaryLet: "You have let it run before, at ", diaryRan: "It has run since, at "}[ran.Kind]; before != "" && ran.What == h.What {
			no = "it does not run again"
			notes = append(notes, before+time.UnixMilli(ran.At).Format("15:04")+".")
			break
		}
	}
	how := "It runs now, once, in the sandbox"
	if h.Asked.Unheld {
		how = "It runs now, once, without a sandbox"
	}
	if h.Asked.Online {
		how += ", with the network"
	}
	how += ". What came of it goes to the model, which goes on with that"
	yes, err := r.prompter.ConfirmCommand(ui.OpenedByUser(ctx), "Let it run after all", "Shall kode run exactly this?", h.Asked.Action, append(notes, how+".")...)
	if errors.Is(err, ui.ErrStoodBack) {
		return slash.Result{Output: fmt.Sprintf("it stays refused for now: nobody had chosen after three minutes, and kode had to go on · /recap allow %d asks again", n)}, nil
	}
	if err != nil || !yes {
		return slash.Result{Output: no}, err
	}
	if err := r.app.mayRunNow(h); err != nil { // the question may have stood there for hours
		return slash.Result{}, err
	}
	return r.letRun(ctx, *h.Asked)
}

// letRun calls the command that the user has said yes to, and tells the agent what came of it.
func (r *repl) letRun(ctx context.Context, asked ui.Request) (slash.Result, error) {
	args, err := json.Marshal(map[string]any{"command": asked.Action, "network": asked.Online, "timeout_ms": letTimeout.Milliseconds()})
	if err != nil {
		return slash.Result{}, err
	}
	drainSignals(r.opts.InterruptCh)
	runCtx, stop := withInterruptCancel(context.WithValue(ctx, letKey{}, &asked), r.opts.InterruptCh)
	defer stop()
	r.activity.Start(ui.ToolCall{Label: "runs " + oneLine(asked.Action), Step: 1, Count: 1})
	out, err := r.app.Tools.Execute(runCtx, "bash", args)
	r.activity.Finish()
	stopped := errors.Is(err, context.Canceled) && ctx.Err() == nil
	switch {
	case stopped:
		out = tools.CallOutput{IsError: true, Summary: "stopped before its end", Content: "The user stopped it before its end. What it had done until then is done."}
	case err != nil:
		return slash.Result{}, err
	case out.UserRejected || keptFrom(out) != "":
		return slash.Result{}, errors.New("it did not run: " + out.Content)
	}
	r.app.diary.note(happened{Kind: diaryLet, What: asked.Action, Bad: out.IsError})
	told := ui.ContextBlock("from_kode", "The user has read this command of yours, which was refused before, and kode has run it once for them:\n"+fence(asked.Action)+
		"\nWhat came of it:\n"+fence(out.Content)+"\nDo not run it again for that. Go on with what waited for it, if anything does.")
	said := "it ran once · " + out.Summary + " · " + ui.ClipOneLine(asked.Action, recapName)
	if out.RewrittenArgs != nil {
		said += "\na hook of yours made this of it: " + plainToolLabel("bash", string(out.RewrittenArgs))
	}
	res := slash.Result{Handled: true, Output: strings.TrimSpace(said + "\n" + ui.TermSafe(textutil.TailUTF8(out.Printed, letShown)))}
	if stopped { // who stops something does not want the agent to begin
		r.session.AddUserContext(told)
		return res, nil
	}
	res.AgentPrompt = told
	return res, nil
}

// fence is text as a block of code, whatever is in it.
func fence(text string) string {
	marks := "```"
	for strings.Contains(text, marks) {
		marks += "`"
	}
	return marks + "\n" + text + "\n" + marks
}
