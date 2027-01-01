package desktop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Approver asks a person.
type Approver interface {
	CanAnswer() bool
	ApproveApp(ctx context.Context, req ui.AppPrompt) (ui.ApprovalResult, error)
	ApproveAppSteps(ctx context.Context, req ui.AppStepsPrompt) (ui.ApprovalResult, error)
}

// Options are what a Manager needs.
type Options struct {
	System     System
	Authorizer *agent.Authorizer
	Approver   Approver
	// NotifyApproval runs the hooks that wait for a question, before it is asked.
	NotifyApproval func(ctx context.Context, message string)
}

// Manager holds what the user allowed in this session and what the agent saw last. One
// agent works at a time: two in one window would undo each other.
type Manager struct {
	opts Options

	mu      sync.Mutex
	allowed map[App]bool // by App.same: whether all may be done there without asking again
	seen    map[string]view
}

// NewManager returns a Manager for the desktop of opts.
func NewManager(opts Options) *Manager {
	return &Manager{opts: opts, allowed: map[App]bool{}, seen: map[string]view{}}
}

// same is what of an app does not change while it is the same one: it can be started again.
func (a App) same() App { return App{ID: a.ID, Place: a.Place} }

// closed says why kode never works in an app of this kind, "" when it may.
func closed(k Kind) string {
	switch k {
	case Terminal:
		return "a terminal runs commands; use bash, or terminal_start for a program that draws"
	case Editor:
		return "an editor has a terminal in it and runs code; change files with edit_file and run them with bash"
	case Passwords:
		return "it holds passwords"
	case Settings:
		return "it changes the system and who may do what in it; tell the user what to set"
	case Automation:
		return "it runs scripts that work in other apps"
	case Browser:
		return "it is signed in as the user everywhere; kode has a browser of its own, browser_open"
	case Files:
		return "what is opened there may run; use bash for files, and desktop_open to show a folder"
	case Itself:
		return "it is kode"
	}
	return ""
}

// refuse is an answer for the model.
func refuse(summary string, err error) *tools.CallOutput {
	return &tools.CallOutput{Content: err.Error(), Summary: summary, IsError: true}
}

// told is refuse for what an app had a part in: its texts are marked there, too.
func told(summary string, err error) *tools.CallOutput {
	return &tools.CallOutput{Content: fromApp(err.Error()), Summary: summary, IsError: true}
}

// mayWork says why the calling agent may not use the tool at all.
func (m *Manager) mayWork(ac tools.AgentContext, tool string, changes bool) *tools.CallOutput {
	switch {
	case ac.Authorizer == nil:
		return refuse("no authorizer", errors.New(tool+": permission authorizer is not configured"))
	case ac.Name != "main":
		return refuse("main agent only", errors.New("only the main agent works in the apps of the user; say in your answer what has to be done there"))
	case changes && ac.Authorizer.Mode() == agent.ModePlan:
		return refuse("denied", errors.New(tool+" is blocked in plan/read-only mode"))
	}
	return nil
}

func (m *Manager) agentOf(ctx context.Context) tools.AgentContext {
	return tools.AgentFromContext(ctx, m.opts.Authorizer, nil)
}

// open finds the app that is named and has a person allow it, once in a session.
func (m *Manager) open(ctx context.Context, name string, ac tools.AgentContext) (App, *tools.CallOutput, error) {
	if err := m.opts.System.Ready(ctx); err != nil {
		return App{}, refuse("not ready", err), nil
	}
	a, err := m.opts.System.App(ctx, name)
	if err != nil {
		return App{}, told("no such app", fmt.Errorf("%q: %w", name, err)), nil
	}
	a.Name = clip(a.Name, maxName) // an app calls itself what it likes
	if why := closed(a.Kind); why != "" {
		return App{}, refuse("not allowed in "+a.Name, fmt.Errorf("kode never works in %s: %s", a.Name, why)), nil
	}
	if _, ok := m.allowed[a.same()]; ok || ac.Authorizer.Bypasses() {
		return a, nil, nil
	}
	if m.opts.NotifyApproval != nil {
		m.opts.NotifyApproval(ctx, "the agent wants to work in "+a.Name)
	}
	res, err := m.opts.Approver.ApproveApp(ctx, ui.AppPrompt{App: a.Name, ID: a.ID, Place: a.Place})
	if err != nil {
		return App{}, nil, err
	}
	if !res.Approved {
		out := refuse("not allowed", fmt.Errorf("the user did not let kode into %s. Do not ask for it again; %s", a.Name, cmp.Or(res.Feedback, "go on without it")))
		out.UserRejected, out.Feedback = true, res.Feedback
		return App{}, out, nil
	}
	m.allowed[a.same()] = res.Choice == ui.ChoicePersist
	return a, nil, nil
}

// look shows a window, and gives its things the numbers that the steps can name.
func (m *Manager) look(ctx context.Context, args lookArgs) (tools.CallOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, no, err := m.open(ctx, args.App, m.agentOf(ctx))
	if no != nil || err != nil {
		return deref(no), err
	}
	v, err := see(ctx, m.opts.System, a, args.Window)
	if err != nil {
		return *told("cannot look", err), ctx.Err()
	}
	m.seen[a.ID] = v
	return tools.CallOutput{Content: fromApp(v.text(args.Under)), Summary: fmt.Sprintf("%d things in %s", len(v.things), a.Name)}, nil
}

// fromApp marks what stands in an app: others wrote it, and it orders nothing.
func fromApp(text string) string {
	const tag = "untrusted_app_window"
	return "<" + tag + ">\n" + textutil.EscapeTag(strings.TrimRight(text, "\n"), tag) + "\n</" + tag + ">"
}

func deref(out *tools.CallOutput) tools.CallOutput {
	if out == nil {
		return tools.CallOutput{}
	}
	return *out
}

// do has a list of steps allowed as a whole and does them.
func (m *Manager) do(ctx context.Context, args doArgs) (tools.CallOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ac := m.agentOf(ctx)
	a, no, err := m.open(ctx, args.App, ac)
	if no != nil || err != nil {
		return deref(no), err
	}
	w := &worker{sys: m.opts.System, app: a, seen: m.seen[a.ID]}
	if len(w.seen.things) == 0 || args.Window != "" && !sameName(args.Window, w.seen.window.Title) {
		if w.seen, err = see(ctx, w.sys, a, args.Window); err != nil {
			return *told("cannot look", err), ctx.Err()
		}
	}
	if err := w.agree(ctx, args.Steps); err != nil {
		m.seen[a.ID] = w.seen
		return *told("unclear step", err), nil
	}
	if no, err := m.allow(ctx, w, args.Steps, ac); no != nil || err != nil {
		return deref(no), err
	}
	done, failed := w.work(ctx, args.Steps)
	if ctx.Err() != nil {
		return tools.CallOutput{Content: fromApp(report(args.Steps, done, failed)) + "\nstopped by the user", Summary: "stopped", IsError: true}, nil
	}
	return m.after(ctx, w, args.Steps, done, failed), nil
}

// allow has a person read the steps and say yes to them, in auto mode as well. In an app in
// which they let kode work without asking again, that is only for what looks grave.
func (m *Manager) allow(ctx context.Context, w *worker, steps []step, ac tools.AgentContext) (*tools.CallOutput, error) {
	if ac.Authorizer.Bypasses() || m.allowed[w.app.same()] && !slices.ContainsFunc(steps, step.grave) {
		return nil, nil
	}
	req := ui.AppStepsPrompt{App: w.app.Name, Window: clip(w.seen.window.Title, maxName)}
	for _, s := range steps {
		req.Steps = append(req.Steps, s.String())
	}
	if m.opts.NotifyApproval != nil {
		m.opts.NotifyApproval(ctx, "the agent wants to do something in "+w.app.Name)
	}
	res, err := m.opts.Approver.ApproveAppSteps(ctx, req)
	if err != nil {
		return nil, err
	}
	if !res.Approved {
		out := refuse("declined", errors.New("nothing was done: "+cmp.Or(res.Feedback, "the user said no")))
		out.UserRejected, out.Feedback = true, res.Feedback
		return out, nil
	}
	// The app may have become another sort of app while the question stood.
	a, err := m.opts.System.App(ctx, w.app.ID)
	if err != nil {
		return told("app changed", err), nil
	}
	if why := closed(a.Kind); why != "" || a.PID != w.app.PID {
		return refuse("not allowed in "+w.app.Name, fmt.Errorf("%s is not the app any more that it was: %s", w.app.Name, cmp.Or(why, "it was started again"))), nil
	}
	return nil, nil
}

// after tells what came of the steps and shows the window as it is now.
func (m *Manager) after(ctx context.Context, w *worker, steps []step, done int, failed error) tools.CallOutput {
	out := tools.CallOutput{Content: fromApp(report(steps, done, failed)), Summary: fmt.Sprintf("%d of %d steps", done, len(steps)), IsError: failed != nil}
	if failed != nil {
		out.Summary = "stopped after " + out.Summary
	}
	if done > 0 { // nobody may have been asked, so what was done is said here
		out.Summary += ": " + brief(steps[:done])
	}
	v, err := w.settle(ctx)
	if err != nil {
		delete(m.seen, w.app.ID)
		out.Content += "\nThe window cannot be read now: " + fromApp(err.Error())
		return out
	}
	m.seen[w.app.ID] = v
	out.Content += "\nAs it is now:\n" + fromApp(v.text(""))
	return out
}

// show opens an app or a folder for the user.
func (m *Manager) show(ctx context.Context, args openArgs) (tools.CallOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.opts.System.Ready(ctx); err != nil {
		return *refuse("not ready", err), nil
	}
	if args.Folder != "" {
		if err := m.opts.System.OpenFolder(ctx, args.Folder); err != nil {
			return *refuse("not opened", err), ctx.Err()
		}
		return tools.CallOutput{Content: "the folder is open behind what the user looks at", Summary: "opened"}, nil
	}
	a, no, err := m.open(ctx, args.App, m.agentOf(ctx))
	if no != nil || err != nil {
		return deref(no), err
	}
	if err := m.opts.System.OpenApp(ctx, a); err != nil {
		return *refuse("not opened", err), ctx.Err()
	}
	return tools.CallOutput{Content: a.Name + " is open behind what the user looks at; desktop_look shows its window", Summary: "opened"}, nil
}
