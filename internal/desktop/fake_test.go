package desktop

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// thing is something in a window of madeUp.
type thing struct {
	Element
	gone    bool
	deaf    bool             // says that it took a text, and keeps the old one
	pressed func(m *madeUp)  // what a press brings about
	filled  func()           // what a text brings about
	err     map[string]error // by press and fill
}

// madeUp is a desktop of this test, on no operating system.
type madeUp struct {
	apps    []App
	windows map[string][]string // titles by App.ID, the front one first
	things  map[string][]*thing // by title
	menus   map[string]*thing   // by path
	did     []string
	can     Ability
	ready   error
	same    map[string]string // the title of a window whose handle is another
	panel   bool              // the front window is a small one, and the menus act on another
}

func (m *madeUp) Ready(context.Context) error { return m.ready }
func (m *madeUp) Abilities() Ability          { return m.can }

func (m *madeUp) App(_ context.Context, name string) (App, error) {
	if i := slices.IndexFunc(m.apps, func(a App) bool { return strings.EqualFold(a.Name, name) || a.ID == name }); i >= 0 {
		return m.apps[i], nil
	}
	return App{}, ErrNoApp
}

func (m *madeUp) OpenApp(_ context.Context, a App) error {
	m.did = append(m.did, "open "+a.Name)
	return nil
}

func (m *madeUp) OpenFolder(_ context.Context, dir string) error {
	m.did = append(m.did, "folder "+dir)
	return nil
}

func (m *madeUp) Windows(_ context.Context, a App) ([]Window, error) {
	var out []Window
	for i, t := range m.windows[a.ID] {
		out = append(out, Window{Title: cmp.Or(m.same[t], t), Menus: i == 0 && !m.panel, Handle: t})
	}
	return out, nil
}

func (m *madeUp) Read(_ context.Context, w Window, limit int) ([]Element, bool, error) {
	var out []Element
	for _, t := range m.things[w.Handle.(string)] {
		if !t.gone {
			out = append(out, t.now())
		}
	}
	return out[:min(len(out), limit)], len(out) <= limit, nil
}

func (t *thing) now() Element {
	e := t.Element
	e.Handle = t
	return e
}

func (m *madeUp) Menu(_ context.Context, _ App, path []string) (Element, []string, error) {
	for way, t := range m.menus {
		if strings.EqualFold(way, strings.Join(path, " > ")) {
			return t.now(), strings.Split(way, " > "), nil
		}
	}
	return Element{}, nil, ErrGone
}

func (m *madeUp) Same(a, b any) bool { return a == b }

func (m *madeUp) Now(_ context.Context, e Element) (Element, error) {
	if t := e.Handle.(*thing); !t.gone {
		return t.now(), nil
	}
	return Element{}, ErrGone
}

func (m *madeUp) Press(_ context.Context, e Element) error {
	t := e.Handle.(*thing)
	if err := t.err["press"]; err != nil {
		return err
	}
	m.did = append(m.did, "press "+t.Name)
	if t.pressed != nil {
		t.pressed(m)
	}
	return nil
}

func (m *madeUp) Fill(_ context.Context, e Element, text string) error {
	t := e.Handle.(*thing)
	m.did = append(m.did, "fill "+t.Name)
	if !t.deaf {
		t.Value = text
	}
	if t.filled != nil {
		t.filled()
	}
	return t.err["fill"]
}

func on(r Role, name string) *thing {
	return &thing{Element: Element{Role: r, Name: name, Enabled: true}}
}

// person answers the questions, and keeps what they were.
type person struct {
	no       bool
	freely   bool // lets kode work in the app without asking again
	away     bool
	apps     []ui.AppPrompt
	steps    []ui.AppStepsPrompt
	meantime func() // between the question and the yes
}

func (p *person) CanAnswer() bool { return !p.away }

func (p *person) ApproveApp(_ context.Context, req ui.AppPrompt) (ui.ApprovalResult, error) {
	p.apps = append(p.apps, req)
	choice := ui.ChoiceYes
	if p.freely {
		choice = ui.ChoicePersist
	}
	return ui.ApprovalResult{Approved: !p.no && !p.away, Choice: choice}, nil
}

func (p *person) ApproveAppSteps(_ context.Context, req ui.AppStepsPrompt) (ui.ApprovalResult, error) {
	p.steps = append(p.steps, req)
	if p.meantime != nil {
		p.meantime()
	}
	return ui.ApprovalResult{Approved: !p.no && !p.away}, nil
}

func authorizer(t *testing.T, mode agent.Mode) *agent.Authorizer {
	t.Helper()
	dir := t.TempDir()
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: string(mode)}, WorktreeRoot: dir, HomeKodeDir: dir + "/home", SandboxAvailable: true})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// bench is a desktop with one app, and a person in front of it.
type bench struct {
	sys  *madeUp
	user *person
	m    *Manager
	ctx  context.Context
}

func newBench(t *testing.T, things ...*thing) *bench {
	t.Helper()
	b := &bench{user: &person{}, ctx: t.Context(), sys: &madeUp{
		can:     CanOpenApps | CanOpenFolders | CanUseMenus,
		apps:    []App{{ID: "app.list", Name: "Lists"}},
		windows: map[string][]string{"app.list": {"Today"}},
		things:  map[string][]*thing{"Today": things}, menus: map[string]*thing{},
	}}
	b.m = NewManager(Options{System: b.sys, Authorizer: authorizer(t, agent.ModeDefault), Approver: b.user})
	return b
}

// call runs a tool as the registry does.
func (b *bench) call(t *testing.T, name string, args any) tools.CallOutput {
	t.Helper()
	all, err := b.m.Tools(b.ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(tl tools.Tool) bool { return tl.Spec().Name == name })
	out, err := all[i].Execute(b.ctx, raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func (b *bench) do(t *testing.T, steps ...step) tools.CallOutput {
	t.Helper()
	return b.call(t, doName, doArgs{App: "lists", Steps: steps})
}
