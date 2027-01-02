package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

// authPerms is slash.PermissionController over a real Authorizer, with the
// modes named as agent spells them.
type authPerms struct{ auth *agent.Authorizer }

func (a authPerms) Mode() string                { return string(a.auth.Mode()) }
func (a authPerms) CycleMode() string           { return string(a.auth.CycleMode()) }
func (a authPerms) Modes() []string             { return []string{"default", "acceptEdits", "auto", "plan"} }
func (a authPerms) ModeDoes(name string) string { return "does " + name }
func (a authPerms) SetMode(name string) error {
	return a.auth.SetMode(agent.Mode(name))
}
func (a authPerms) Rules() []config.PermissionRule        { return a.auth.Rules() }
func (a authPerms) RuleFile(src config.RuleSource) string { return a.auth.RuleFile(src) }
func (a authPerms) EditRule(src config.RuleSource, from, to config.RuleList, prefix string) error {
	return a.auth.EditRule(src, from, to, prefix)
}
func (a authPerms) Domains() []config.DomainRule { return a.auth.Domains() }
func (a authPerms) EditDomain(src config.RuleSource, from, to config.RuleList, domain string) error {
	return a.auth.EditDomain(src, from, to, domain)
}

func (a authPerms) OutsideKinds() []string      { return a.auth.OutsideKinds() }
func (a authPerms) SandboxOff() bool            { return a.auth.SandboxOff() }
func (a authPerms) TakeBackOutside(kind string) { a.auth.TakeBackOutside(kind) }

// mcpPerms is authPerms with the MCP tool extension /permissions offers.
type mcpPerms struct{ authPerms }

func (m mcpPerms) MCPTools() []config.MCPToolRule { return m.auth.MCPTools() }
func (m mcpPerms) EditMCPTool(src config.RuleSource, from, to config.RuleList, tool string) error {
	return m.auth.EditMCPTool(src, from, to, tool)
}

// basePerms is a PermissionController without the optional web domain and MCP
// tool extensions.
type basePerms struct{ slash.PermissionController }

// lockedModePerms is authPerms whose mode cannot be changed, as a session
// whose mode another party holds.
type lockedModePerms struct{ authPerms }

func (lockedModePerms) SetMode(string) error {
	return errors.New("the mode is locked for this session")
}

type fakeTrust struct {
	t       slash.RemoteTrust
	revoked bool
	// err makes RemoteTrust fail, as an unreadable remote.yaml does;
	// revokeErr makes RevokeRemoteTrust fail.
	err       error
	revokeErr error
}

func (f *fakeTrust) RemoteTrust() (slash.RemoteTrust, error) { return f.t, f.err }
func (f *fakeTrust) RevokeRemoteTrust() error {
	if f.revokeErr != nil {
		return f.revokeErr
	}
	f.revoked, f.t.Trusted = true, false
	return nil
}

type permsFixture struct {
	auth               *agent.Authorizer
	globalPath, permFn string
	trust              *fakeTrust
}

func newPermsFixture(t *testing.T, tweak ...func(*agent.AuthorizerOptions)) permsFixture {
	t.Helper()
	dir := t.TempDir()
	f := permsFixture{
		globalPath: filepath.Join(dir, "config.yaml"),
		permFn:     filepath.Join(dir, "projects", "p", "permissions.yaml"),
		trust:      &fakeTrust{t: slash.RemoteTrust{Key: "example.invalid/demo/mux-memory", Server: "https://kode.example", Trusted: true, Code: true}},
	}
	if err := os.WriteFile(f.globalPath, []byte("# mine\npermissions:\n  allow_commands:\n    - go test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(f.permFn), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.permFn, []byte("# grants\nallow_commands:\n  - cargo test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := agent.AuthorizerOptions{
		Config: config.PermissionsConfig{
			DefaultMode:   "default",
			AllowCommands: []string{"go test", "make"},
			AskCommands:   []string{"git push"},
		},
		WorktreeRoot:        dir,
		PermissionsFilePath: f.permFn,
		SandboxAvailable:    true,
		GlobalConfigPath:    f.globalPath,
		RepoRules:           config.PermissionsConfig{AskCommands: []string{"git push"}},
		SessionAllow:        []string{"make"},
	}
	for _, fn := range tweak {
		fn(&opts)
	}
	auth, err := agent.NewAuthorizer(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.auth = auth
	return f
}

func (f permsFixture) router(picker slash.SessionPicker) *slash.Router {
	return f.routerTuned(picker, nil)
}

// routerTuned builds the /permissions router of this fixture, letting a test
// change the options first.
func (f permsFixture) routerTuned(picker slash.SessionPicker, tweak func(*slash.Options)) *slash.Router {
	opts := slash.Options{Permissions: authPerms{f.auth}, RemoteTrust: f.trust, Picker: picker}
	if tweak != nil {
		tweak(&opts)
	}
	return slash.NewRouter(opts)
}

func TestPermissionsTextListsEveryRuleWithItsSource(t *testing.T) {
	t.Parallel()
	f := newPermsFixture(t)
	for _, cmd := range []string{"/permissions", "/permission"} {
		res, err := f.router(nil).Dispatch(context.Background(), cmd)
		if err != nil || !res.Handled {
			t.Fatalf("%s = (%+v, %v)", cmd, res, err)
		}
		for _, want := range []string{
			"mode     default (shift+tab or /permissions cycle to switch)",
			"allow  go test     all projects · ~/.kode/config.yaml",
			"allow  cargo test  this project · permissions.yaml",
			"ask    git push    repository .kode.yaml · read-only",
			"allow  make        this session only",
			"example.invalid/demo/mux-memory  trusted · kode.example · code upload on",
		} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("%s output missing %q:\n%s", cmd, want, res.Output)
			}
		}
	}
}

func TestPermissionsPickerRows(t *testing.T) {
	t.Parallel()
	f := newPermsFixture(t)
	p := &scriptDialogs{}
	if _, err := f.router(p).Dispatch(context.Background(), "/permissions"); err != nil {
		t.Fatal(err)
	}
	rows := p.items[0]
	if len(rows) != 7 || rows[0].Label != "Mode" || !strings.HasPrefix(rows[0].Note, "default") || rows[6].Label != "+ Add a rule…" {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[3].Label != "ask    git push" || len(rows[3].Keys) != 0 {
		t.Fatalf("repository rule row = %+v, want it read-only", rows[3])
	}
	if len(rows[1].Keys) != 2 || len(rows[5].Keys) != 1 || rows[5].Keys[0].Label != "revoke" {
		t.Fatalf("rule keys %+v, remote keys %+v", rows[1].Keys, rows[5].Keys)
	}
}

// What the user has let out of the sandbox for the session is listed, and can be taken back.
func TestPermissionsTakesBackWhatRunsOutsideTheSandbox(t *testing.T) {
	t.Parallel()
	f := newPermsFixture(t)
	for range 2 {
		if err := f.auth.AllowOutside([]string{"kubectl get", "docker ps"}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := f.router(nil).Dispatch(t.Context(), "/permissions")
	if err != nil || !strings.Contains(res.Output, "outside the sandbox:\n  docker ps    this session only\n  kubectl get  this session only") {
		t.Fatalf("%v:\n%s", err, res.Output)
	}
	p := &scriptDialogs{picks: []pickAnswer{{idx: 6}}}
	res, err = f.router(p).Dispatch(t.Context(), "/permissions")
	if rows := p.items[0]; err != nil || rows[6].Label != "outside the sandbox  kubectl get" || !strings.Contains(res.Output, "kode asks again before kubectl get runs outside the sandbox") {
		t.Fatalf("%v, %+v:\n%s", err, p.items, res.Output)
	}
	if left := f.auth.OutsideKinds(); len(left) != 1 || left[0] != "docker ps" {
		t.Errorf("left are %q", left)
	}
}

func TestPermissionsPickerEditsRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("d removes a project rule after asking", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{2, 'd'}}, confirms: []bool{true}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "removed allow rule cargo test") || len(p.questions) != 1 {
			t.Fatalf("= (%+v, %v), questions %q", res, err, p.questions)
		}
		raw, _ := os.ReadFile(f.permFn)
		if strings.Contains(string(raw), "cargo test") || !strings.Contains(string(raw), "# grants") {
			t.Fatalf("permissions.yaml = %q", raw)
		}
	})

	t.Run("m moves a global rule to deny", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{1, 'm'}, {1, 0}}} // others: ask, deny
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "moved go test from allow to deny") {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		if pl := f.auth.EvaluateShell("go test ./..."); pl.Decision != agent.DecisionDeny {
			t.Fatalf("moved rule not live: %+v", pl)
		}
		raw, _ := os.ReadFile(f.globalPath)
		if !strings.Contains(string(raw), "# mine") || !strings.Contains(string(raw), "deny_commands:\n    - go test") {
			t.Fatalf("config.yaml = %q", raw)
		}
	})

	t.Run("add asks for the prefix, the list and the scope", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{lines: []string{"npm publish"}, picks: []pickAnswer{{6, 0}, {2, 0}, {0, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "added deny rule npm publish (this project · permissions.yaml)" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		raw, _ := os.ReadFile(f.permFn)
		if !strings.Contains(string(raw), "deny_commands:\n  - npm publish") {
			t.Fatalf("permissions.yaml = %q", raw)
		}
	})

	t.Run("enter on the mode switches it", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{0, 0}, {2, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "permission mode set to auto" || f.auth.Mode() != agent.ModeAuto {
			t.Fatalf("= (%+v, %v), mode %s", res, err, f.auth.Mode())
		}
		if !p.items[1][0].Current {
			t.Fatalf("mode rows %+v, want the current mode marked", p.items[1])
		}
	})

	t.Run("d on the remote row revokes trust", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{5, 'd'}}, confirms: []bool{true}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || !f.trust.revoked || !strings.Contains(res.Output, "revoked remote memory trust") {
			t.Fatalf("= (%+v, %v), revoked %v", res, err, f.trust.revoked)
		}
	})

	t.Run("lists and removes persisted web domains", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		if err := f.auth.PersistWebDomain("docs.example.com"); err != nil {
			t.Fatalf("PersistWebDomain: %v", err)
		}
		textRes, err := f.router(nil).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(textRes.Output, "web domains:") || !strings.Contains(textRes.Output, "allow  docs.example.com  this project · permissions.yaml") {
			t.Fatalf("text /permissions = (%+v, %v)", textRes, err)
		}

		// Row 0 is Mode, rows 1..4 are the 4 command rules, row 5 is the web domain.
		p := &scriptDialogs{picks: []pickAnswer{{5, 'd'}}, confirms: []bool{true}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "removed allow web domain docs.example.com") {
			t.Fatalf("remove web domain = (%+v, %v)", res, err)
		}
		if dec, _ := f.auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionAsk {
			t.Fatalf("after removal, domain decision = %s, want ask", dec)
		}
	})
}

func TestPermissionsCommandTakesAController(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("without a controller it says so", func(t *testing.T) {
		t.Parallel()
		r := slash.NewRouter(slash.Options{})
		for _, cmd := range []string{"/permissions", "/permissions cycle"} {
			res, err := r.Dispatch(ctx, cmd)
			if err != nil || res.Output != "permission controller is not initialized" {
				t.Errorf("%s = (%+v, %v), want the not-initialized notice", cmd, res, err)
			}
		}
	})

	t.Run("cycle switches to the next mode", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		res, err := f.router(nil).Dispatch(ctx, "/permissions cycle")
		if err != nil || res.Output != "permission mode set to acceptEdits" || f.auth.Mode() != agent.ModeAcceptEdits {
			t.Fatalf("/permissions cycle = (%+v, %v), mode %s", res, err, f.auth.Mode())
		}
		res, err = f.router(nil).Dispatch(ctx, "/permissions  CYCLE")
		if err != nil || res.Output != "permission mode set to auto" {
			t.Fatalf("/permissions  CYCLE = (%+v, %v)", res, err)
		}
	})

	t.Run("any other argument is a usage error", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		if _, err := f.router(nil).Dispatch(ctx, "/permissions allow"); err == nil || err.Error() != "usage: /permissions or /permissions cycle" {
			t.Fatalf("/permissions allow = %v, want the usage error", err)
		}
	})
}

func TestPermissionsTextSandboxStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		status *sandbox.Status
		want   string
	}{
		{"not checked", nil, "  sandbox  not checked"},
		{"available", &sandbox.Status{Available: true, Backend: "seatbelt", Detail: "writes stay in the worktree"}, "  sandbox  seatbelt (writes stay in the worktree)"},
		{"unavailable", &sandbox.Status{Available: false, Backend: "landlock", Detail: "kernel too old"}, "  sandbox  unavailable (kernel too old)"},
	} {
		f := newPermsFixture(t)
		r := f.routerTuned(nil, func(o *slash.Options) { o.SandboxStatus = tc.status })
		res, err := r.Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, tc.want) {
			t.Errorf("%s: /permissions = (%+v, %v), want %q", tc.name, res, err, tc.want)
		}
	}
}

// A controller that offers only the base methods still gets a working screen,
// without the web domain and MCP tool sections.
func TestPermissionsTextSkipsMissingExtensions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := newPermsFixture(t)
	p := &scriptDialogs{}
	r := f.routerTuned(p, func(o *slash.Options) { o.Permissions = basePerms{authPerms{f.auth}} })
	if _, err := r.Dispatch(ctx, "/permissions"); err != nil {
		t.Fatal(err)
	}
	if rows := p.items[0]; len(rows) != 7 || rows[5].Label != "Remote memory  example.invalid/demo/mux-memory" {
		t.Fatalf("rows = %+v, want Mode, four rules, the remote row and add", rows)
	}
	res, err := r.Dispatch(ctx, "/permissions")
	if err != nil || strings.Contains(res.Output, "web domains") || strings.Contains(res.Output, "mcp tools") {
		t.Fatalf("text /permissions = (%+v, %v), want neither optional section", res, err)
	}
}

func TestPermissionsTextWithoutRulesOrTrustController(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("a session with no rules says so", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t, func(o *agent.AuthorizerOptions) {
			o.Config = config.PermissionsConfig{DefaultMode: "default"}
			o.RepoRules = config.PermissionsConfig{}
			o.SessionAllow = nil
			o.PermissionsFilePath = filepath.Join(t.TempDir(), "projects", "q", "permissions.yaml")
		})
		res, err := f.router(nil).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "\nrules: none") || !strings.Contains(res.Output, "mode     default") {
			t.Fatalf("text /permissions = (%+v, %v), want no rules", res, err)
		}
	})

	t.Run("a session without a remote trust controller shows no remote row", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{}
		r := f.routerTuned(p, func(o *slash.Options) { o.RemoteTrust = nil })
		if _, err := r.Dispatch(ctx, "/permissions"); err != nil {
			t.Fatal(err)
		}
		if rows := p.items[0]; len(rows) != 6 || rows[5].Label != "+ Add a rule…" {
			t.Fatalf("rows = %+v, want no remote row", rows)
		}
		res, err := r.Dispatch(ctx, "/permissions")
		if err != nil || strings.Contains(res.Output, "remote memory") {
			t.Fatalf("text /permissions = (%+v, %v), want no remote section", res, err)
		}
	})
}

func TestPermissionsTextRemoteTrust(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no recorded trust leaves the section and the row out", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		f.trust.t.Key = ""
		res, err := f.router(nil).Dispatch(ctx, "/permissions")
		if err != nil || strings.Contains(res.Output, "remote memory") {
			t.Fatalf("text /permissions = (%+v, %v), want no remote memory lines", res, err)
		}
		p := &scriptDialogs{}
		if _, err := f.router(p).Dispatch(ctx, "/permissions"); err != nil {
			t.Fatal(err)
		}
		if rows := p.items[0]; len(rows) != 6 || rows[5].Label != "+ Add a rule…" {
			t.Fatalf("rows = %+v, want Mode, four rules and the add row", rows)
		}
	})

	t.Run("an unreadable trust is shown in the text and stops the picker", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		f.trust.err = errors.New("remote.yaml: permission denied")
		res, err := f.router(nil).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "\nremote memory: unreadable (remote.yaml: permission denied)") {
			t.Fatalf("text /permissions = (%+v, %v)", res, err)
		}
		p := &scriptDialogs{}
		if _, err := f.router(p).Dispatch(ctx, "/permissions"); err == nil || err.Error() != "remote.yaml: permission denied" {
			t.Fatalf("picker /permissions = %v, want the trust error", err)
		}
		if len(p.items) != 0 {
			t.Errorf("the picker opened %d dialogs before reporting the error", len(p.items))
		}
	})
}

func TestPermissionsRevokesRemoteTrust(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("enter on a row that is not trusted says so", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		f.trust.t.Trusted = false
		p := &scriptDialogs{picks: []pickAnswer{{5, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "remote memory for example.invalid/demo/mux-memory is not trusted in this checkout" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		if len(p.items[0][5].Keys) != 0 || f.trust.revoked {
			t.Errorf("row keys %+v, revoked %v", p.items[0][5].Keys, f.trust.revoked)
		}
	})

	t.Run("answering no keeps the trust", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{5, 'd'}}, confirms: []bool{false}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" || f.trust.revoked || !f.trust.t.Trusted {
			t.Fatalf("= (%+v, %v), revoked %v, trusted %v", res, err, f.trust.revoked, f.trust.t.Trusted)
		}
		if len(p.questions) != 1 || p.questions[0] != "Stop syncing memory with example.invalid/demo/mux-memory from this checkout?" {
			t.Errorf("questions = %q", p.questions)
		}
	})

	t.Run("a revocation that fails is reported", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		f.trust.revokeErr = errors.New("remote.yaml is read-only")
		p := &scriptDialogs{picks: []pickAnswer{{5, 'd'}}, confirms: []bool{true}}
		if _, err := f.router(p).Dispatch(ctx, "/permissions"); err == nil || err.Error() != "remote.yaml is read-only" {
			t.Fatalf("= %v, want the revocation error", err)
		}
		if f.trust.revoked || !f.trust.t.Trusted {
			t.Errorf("revoked %v, trusted %v after a failed revocation", f.trust.revoked, f.trust.t.Trusted)
		}
	})
}

func TestPermissionsRuleEnterActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("enter offers remove and the other lists", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		// Row 2 is the project's allow rule "cargo test".
		p := &scriptDialogs{picks: []pickAnswer{{2, 0}, {1, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "moved cargo test from allow to ask (this project · permissions.yaml)" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		acts := p.items[1]
		if len(acts) != 3 || acts[0].Label != "Remove" || acts[1].Label != "Move to ask" || acts[2].Label != "Move to deny" {
			t.Fatalf("actions = %+v", acts)
		}
		if pl := f.auth.EvaluateShell("cargo test"); pl.Decision != agent.DecisionAsk {
			t.Errorf("after moving to ask, decision = %s, want ask", pl.Decision)
		}
	})

	t.Run("enter then remove asks first", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{2, 0}, {0, 0}}, confirms: []bool{false}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("answering no = (%+v, %v)", res, err)
		}
		if len(p.questions) != 1 || p.questions[0] != `Remove the allow rule "cargo test" (this project · permissions.yaml)?` {
			t.Fatalf("questions = %q", p.questions)
		}
		if pl := f.auth.EvaluateShell("cargo test"); pl.Decision != agent.DecisionAllow {
			t.Errorf("after answering no, decision = %s, want allow", pl.Decision)
		}

		p2 := &scriptDialogs{picks: []pickAnswer{{2, 0}, {0, 0}}, confirms: []bool{true}}
		res, err = f.router(p2).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "removed allow rule cargo test (this project · permissions.yaml)" {
			t.Fatalf("answering yes = (%+v, %v)", res, err)
		}
		if pl := f.auth.EvaluateShell("cargo test"); pl.Decision == agent.DecisionAllow {
			t.Errorf("after removal, decision = %s, want it no longer allowed", pl.Decision)
		}
	})

	t.Run("escape in the action list changes nothing", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{2, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" || len(p.questions) != 0 {
			t.Fatalf("= (%+v, %v), questions %q", res, err, p.questions)
		}
		if pl := f.auth.EvaluateShell("cargo test"); pl.Decision != agent.DecisionAllow {
			t.Errorf("decision = %s, want allow", pl.Decision)
		}
	})
}

func TestPermissionsRuleMoveKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := newPermsFixture(t)
	// Row 4 is the session's allow rule "make".
	p := &scriptDialogs{picks: []pickAnswer{{4, 'm'}, {0, 0}}}
	res, err := f.router(p).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "moved make from allow to ask (this session only)" {
		t.Fatalf("= (%+v, %v)", res, err)
	}
	if p.titles[1] != "Move make to" {
		t.Errorf("dialog title = %q", p.titles[1])
	}
	if items := p.items[1]; len(items) != 2 || items[0].Label != "ask" || items[1].Label != "deny" || items[0].Note != "always ask first, in every mode" {
		t.Errorf("target lists = %+v", items)
	}
	if pl := f.auth.EvaluateShell("make"); pl.Decision != agent.DecisionAsk {
		t.Errorf("after moving to ask, decision = %s, want ask", pl.Decision)
	}

	p2 := &scriptDialogs{picks: []pickAnswer{{4, 'm'}}}
	res, err = f.router(p2).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "cancelled" {
		t.Fatalf("escape at the target list = (%+v, %v)", res, err)
	}
}

func TestPermissionsRepositoryRuleIsReadOnly(t *testing.T) {
	t.Parallel()
	for _, key := range []rune{0, 'm', 'd'} { // no key is offered, and one that comes all the same does nothing
		f := newPermsFixture(t)
		before := readTextFile(t, f.permFn)
		p := &scriptDialogs{picks: []pickAnswer{{3, key}}}
		res, err := f.router(p).Dispatch(t.Context(), "/permissions")
		want := "git push comes from the repository's .kode.yaml; edit that file to change it"
		if err != nil || res.Output != want {
			t.Fatalf("%q: = (%+v, %v), want %q", key, res, err, want)
		}
		if len(p.questions) != 0 {
			t.Errorf("%q: the reply asked %q", key, p.questions)
		}
		if after := readTextFile(t, f.permFn); after != before {
			t.Errorf("%q: permissions.yaml changed: %s", key, after)
		}
	}
}

func TestPermissionsRuleWithoutItsFileFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		picks    []pickAnswer
		confirms []bool
	}{
		{"remove", []pickAnswer{{1, 'd'}}, []bool{true}},
		{"move", []pickAnswer{{1, 'm'}, {0, 0}}, nil},
	} {
		f := newPermsFixture(t)
		if err := os.Remove(f.globalPath); err != nil {
			t.Fatal(err)
		}
		p := &scriptDialogs{picks: tc.picks, confirms: tc.confirms}
		_, err := f.router(p).Dispatch(ctx, "/permissions")
		if err == nil || !strings.Contains(err.Error(), f.globalPath+" does not exist; /setup creates it") {
			t.Errorf("%s: /permissions = %v, want the missing-file error", tc.name, err)
		}
		if pl := f.auth.EvaluateShell("go test"); pl.Decision != agent.DecisionAllow {
			t.Errorf("%s: live decision = %s, want the rule still in force", tc.name, pl.Decision)
		}
	}
}

func TestPermissionsAddRuleCancelsAtEachStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		lines []string
		picks []pickAnswer
	}{
		{"escape at the prefix prompt", nil, []pickAnswer{{6, 0}}},
		{"an empty prefix", []string{""}, []pickAnswer{{6, 0}}},
		{"escape at the list prompt", []string{"npm publish"}, []pickAnswer{{6, 0}}},
		{"escape at the scope prompt", []string{"npm publish"}, []pickAnswer{{6, 0}, {0, 0}}},
	} {
		f := newPermsFixture(t)
		p := &scriptDialogs{lines: tc.lines, picks: tc.picks}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" {
			t.Errorf("%s: = (%+v, %v), want cancelled", tc.name, res, err)
		}
		if raw := readTextFile(t, f.permFn); strings.Contains(raw, "npm publish") {
			t.Errorf("%s: permissions.yaml = %q, want no saved rule", tc.name, raw)
		}
	}
}

func TestPermissionsAddRuleSavesToTheChosenScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("a session rule lives only in this session", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{lines: []string{"npm publish"}, picks: []pickAnswer{{6, 0}, {0, 0}, {2, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "added allow rule npm publish (this session only)" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		if pl := f.auth.EvaluateShell("npm publish"); pl.Decision != agent.DecisionAllow {
			t.Errorf("live decision = %s, want allow", pl.Decision)
		}
		if raw := readTextFile(t, f.permFn); strings.Contains(raw, "npm publish") {
			t.Errorf("a session rule was written to permissions.yaml: %s", raw)
		}
	})

	t.Run("a global rule is written to config.yaml", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{lines: []string{"npm publish"}, picks: []pickAnswer{{6, 0}, {2, 0}, {1, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "added deny rule npm publish (all projects · ~/.kode/config.yaml)" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		if raw := readTextFile(t, f.globalPath); !strings.Contains(raw, "deny_commands:\n    - npm publish") {
			t.Errorf("config.yaml = %q", raw)
		}
	})

	t.Run("an allow rule for a shell is refused", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		before := readTextFile(t, f.permFn)
		p := &scriptDialogs{lines: []string{"sh"}, picks: []pickAnswer{{6, 0}, {0, 0}, {0, 0}}}
		_, err := f.router(p).Dispatch(ctx, "/permissions")
		if err == nil || !strings.Contains(err.Error(), `an allow rule for "sh" would allow any command`) {
			t.Fatalf("= %v, want the refused allow rule", err)
		}
		if after := readTextFile(t, f.permFn); after != before {
			t.Errorf("permissions.yaml changed: %s", after)
		}
	})
}

func TestPermissionsAddRuleWithoutAGlobalConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := newPermsFixture(t, func(o *agent.AuthorizerOptions) { o.GlobalConfigPath = "" })
	p := &scriptDialogs{lines: []string{"npm publish"}, picks: []pickAnswer{{6, 0}, {2, 0}, {0, 0}}}
	res, err := f.router(p).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "added deny rule npm publish (this project · permissions.yaml)" {
		t.Fatalf("= (%+v, %v)", res, err)
	}
	scopes := p.items[2]
	if len(scopes) != 2 || scopes[0].Label != "this project · permissions.yaml" || scopes[1].Label != "this session only" {
		t.Errorf("scopes = %+v", scopes)
	}
}

func TestPermissionsModeList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("escape leaves the mode alone", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{0, 0}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" || f.auth.Mode() != agent.ModeDefault {
			t.Fatalf("= (%+v, %v), mode %s", res, err, f.auth.Mode())
		}
	})

	t.Run("a mode that cannot be set is reported", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{0, 0}, {2, 0}}}
		r := f.routerTuned(p, func(o *slash.Options) { o.Permissions = lockedModePerms{authPerms{f.auth}} })
		if _, err := r.Dispatch(ctx, "/permissions"); err == nil || !strings.Contains(err.Error(), "the mode is locked for this session") {
			t.Fatalf("= %v, want the SetMode error", err)
		}
		if f.auth.Mode() != agent.ModeDefault {
			t.Errorf("mode = %s after a failed switch", f.auth.Mode())
		}
	})
}

// readTextFile returns the content of path.
func readTextFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// domainPermsFixture is the /permissions fixture with a project allow and a
// project deny web domain.
func domainPermsFixture(t *testing.T) permsFixture {
	t.Helper()
	f := newPermsFixture(t)
	if err := f.auth.EditDomain(config.SourceProject, "", config.RuleAllow, "docs.example.com"); err != nil {
		t.Fatalf("add allow domain: %v", err)
	}
	if err := f.auth.EditDomain(config.SourceProject, "", config.RuleDeny, "ads.example.com"); err != nil {
		t.Fatalf("add deny domain: %v", err)
	}
	return f
}

func TestPermissionsDomainRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := domainPermsFixture(t)
	p := &scriptDialogs{}
	if _, err := f.router(p).Dispatch(ctx, "/permissions"); err != nil {
		t.Fatal(err)
	}
	rows := p.items[0]
	// Rows: 0 Mode, 1..4 command rules, 5 allow docs, 6 deny ads, 7 remote, 8 add.
	if len(rows) != 9 || rows[5].Label != "web allow  docs.example.com" || rows[5].Note != "this project · permissions.yaml" || len(rows[5].Keys) != 2 {
		t.Fatalf("allow domain row = %+v", rows)
	}
	if rows[6].Label != "web deny   ads.example.com" || rows[6].Note != "this project · permissions.yaml" {
		t.Fatalf("deny domain row = %+v", rows[6])
	}
}

func TestPermissionsDomainEnterActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := domainPermsFixture(t)
	// Row 6 is the deny rule for ads.example.com.
	p := &scriptDialogs{picks: []pickAnswer{{6, 0}, {1, 0}}}
	res, err := f.router(p).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "moved web domain ads.example.com from deny to allow (this project · permissions.yaml)" {
		t.Fatalf("= (%+v, %v)", res, err)
	}
	if acts := p.items[1]; len(acts) != 2 || acts[0].Label != "Remove" || acts[1].Label != "Move to allow" {
		t.Fatalf("actions = %+v", acts)
	}
	if dec, _ := f.auth.EvaluateDomain("ads.example.com"); dec != agent.DecisionAllow {
		t.Errorf("after moving to allow, decision = %s, want allow", dec)
	}
	loaded, err := config.LoadProjectPermissions(f.permFn)
	if err != nil || len(loaded.DenyDomains) != 0 || len(loaded.AllowDomains) != 2 {
		t.Fatalf("permissions.yaml = (%+v, %v)", loaded, err)
	}

	// The same row is now the allow rule; removing it asks first.
	p2 := &scriptDialogs{picks: []pickAnswer{{6, 0}, {0, 0}}, confirms: []bool{true}}
	res, err = f.router(p2).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "removed allow web domain ads.example.com (this project · permissions.yaml)" {
		t.Fatalf("remove = (%+v, %v)", res, err)
	}
	if len(p2.questions) != 1 || !strings.Contains(p2.questions[0], `Remove the allow web domain "ads.example.com"`) {
		t.Errorf("questions = %q", p2.questions)
	}
	if dec, _ := f.auth.EvaluateDomain("ads.example.com"); dec != agent.DecisionAsk {
		t.Errorf("after removal, decision = %s, want ask", dec)
	}
}

func TestPermissionsDomainMoveKeyAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("m moves a domain directly", func(t *testing.T) {
		t.Parallel()
		f := domainPermsFixture(t)
		p := &scriptDialogs{picks: []pickAnswer{{5, 'm'}}}
		res, err := f.router(p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "moved web domain docs.example.com from allow to deny (this project · permissions.yaml)" {
			t.Fatalf("= (%+v, %v)", res, err)
		}
		if dec, _ := f.auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionDeny {
			t.Errorf("after moving to deny, decision = %s, want deny", dec)
		}
	})

	t.Run("escape and no keep the domain", func(t *testing.T) {
		t.Parallel()
		f := domainPermsFixture(t)
		for _, tc := range []struct {
			name     string
			picks    []pickAnswer
			confirms []bool
		}{
			{"escape at the actions", []pickAnswer{{5, 0}}, nil},
			{"no at the question", []pickAnswer{{5, 0}, {0, 0}}, []bool{false}},
		} {
			p := &scriptDialogs{picks: tc.picks, confirms: tc.confirms}
			res, err := f.router(p).Dispatch(ctx, "/permissions")
			if err != nil || res.Output != "cancelled" {
				t.Errorf("%s: = (%+v, %v), want cancelled", tc.name, res, err)
			}
		}
		if dec, _ := f.auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionAllow {
			t.Errorf("decision = %s, want allow", dec)
		}
	})
}

func TestPermissionsDomainEditTheFileCannotMake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		picks    []pickAnswer
		confirms []bool
	}{
		{"remove", []pickAnswer{{5, 'd'}}, []bool{true}},
		{"move", []pickAnswer{{5, 'm'}}, nil},
	} {
		f := domainPermsFixture(t)
		// The session still holds the domain; the file no longer lists it.
		if err := os.WriteFile(f.permFn, []byte("# grants\nallow_commands:\n  - cargo test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &scriptDialogs{picks: tc.picks, confirms: tc.confirms}
		_, err := f.router(p).Dispatch(ctx, "/permissions")
		if err == nil || !strings.Contains(err.Error(), `"docs.example.com" is not in allow_domains of `+f.permFn) {
			t.Errorf("%s: = %v, want the missing domain named with the file", tc.name, err)
		}
		if dec, _ := f.auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionAllow {
			t.Errorf("%s: decision = %s, want the domain still allowed", tc.name, dec)
		}
	}
}

const (
	mcpAllowCommit = "mcp__git__commit"
	mcpDenyDelete  = "mcp__git__delete"
	mcpAllowStatus = "mcp__git__status"
	mcpDenyRevert  = "mcp__git__revert"
)

// mcpPermsFixture is the /permissions fixture with a global allow and deny, a
// project allow and a repository deny MCP tool rule. The tool names have equal
// lengths so the text rows line up without padding.
func mcpPermsFixture(t *testing.T) permsFixture {
	t.Helper()
	f := newPermsFixture(t, func(o *agent.AuthorizerOptions) {
		o.Config.AllowMCPTools = []string{mcpAllowCommit}
		o.Config.DenyMCPTools = []string{mcpDenyDelete}
		o.RepoRules.DenyMCPTools = []string{mcpDenyRevert}
	})
	if err := f.auth.PersistMCPTool(mcpAllowStatus); err != nil {
		t.Fatalf("PersistMCPTool: %v", err)
	}
	return f
}

// mcpRouter is the /permissions router over the MCP tool extension.
func mcpRouter(f permsFixture, picker slash.SessionPicker) *slash.Router {
	return f.routerTuned(picker, func(o *slash.Options) { o.Permissions = mcpPerms{authPerms{f.auth}} })
}

func TestPermissionsMCPText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("lists MCP tools with their source", func(t *testing.T) {
		t.Parallel()
		f := mcpPermsFixture(t)
		res, err := mcpRouter(f, nil).Dispatch(ctx, "/permissions")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"\nmcp tools:",
			"\n  allow  mcp__git__commit  all projects · ~/.kode/config.yaml",
			"\n  deny   mcp__git__delete  all projects · ~/.kode/config.yaml",
			"\n  allow  mcp__git__status  this project · permissions.yaml",
			"\n  deny   mcp__git__revert  repository .kode.yaml · read-only",
		} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("text output missing %q:\n%s", want, res.Output)
			}
		}
	})

	t.Run("no rules says none", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t)
		res, err := mcpRouter(f, nil).Dispatch(ctx, "/permissions")
		if err != nil || !strings.Contains(res.Output, "\nmcp tools: none") {
			t.Fatalf("text /permissions = (%+v, %v), want the empty MCP section", res, err)
		}
	})

	t.Run("a controller without the extension shows no MCP section", func(t *testing.T) {
		t.Parallel()
		f := newPermsFixture(t, func(o *agent.AuthorizerOptions) { o.Config.AllowMCPTools = []string{mcpAllowCommit} })
		res, err := f.router(nil).Dispatch(ctx, "/permissions")
		if err != nil || strings.Contains(res.Output, "mcp tools") {
			t.Fatalf("text /permissions = (%+v, %v), want no MCP section", res, err)
		}
	})
}

func TestPermissionsMCPRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := mcpPermsFixture(t)
	p := &scriptDialogs{}
	if _, err := mcpRouter(f, p).Dispatch(ctx, "/permissions"); err != nil {
		t.Fatal(err)
	}
	rows := p.items[0]
	// Rows: 0 Mode, 1..4 command rules, 5..8 MCP tools, 9 remote, 10 add.
	if len(rows) != 11 || rows[5].Label != "mcp allow  mcp__git__commit" || rows[7].Label != "mcp allow  mcp__git__status" {
		t.Fatalf("MCP rows = %+v", rows[5:9])
	}
	if len(rows[5].Keys) != 2 || len(rows[7].Keys) != 2 || len(rows[8].Keys) != 0 {
		t.Fatalf("keys: global %+v, project %+v, repository %+v", rows[5].Keys, rows[7].Keys, rows[8].Keys)
	}
	if rows[8].Note != "repository .kode.yaml · read-only" {
		t.Errorf("repository MCP row note = %q", rows[8].Note)
	}
}

func TestPermissionsMCPEnterActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := mcpPermsFixture(t)
	// Row 7 is the project's allow rule for mcp__git__status.
	p := &scriptDialogs{picks: []pickAnswer{{7, 0}, {1, 0}}}
	res, err := mcpRouter(f, p).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "moved MCP tool mcp__git__status from allow to deny (this project · permissions.yaml)" {
		t.Fatalf("= (%+v, %v)", res, err)
	}
	if acts := p.items[1]; len(acts) != 2 || acts[0].Label != "Remove" || acts[1].Label != "Move to deny" {
		t.Fatalf("actions = %+v", acts)
	}
	if dec, _ := f.auth.EvaluateMCPTool(mcpAllowStatus, mcpAllowStatus); dec != agent.DecisionDeny {
		t.Errorf("after moving to deny, decision = %s, want deny", dec)
	}
	loaded, err := config.LoadProjectPermissions(f.permFn)
	if err != nil || len(loaded.AllowMCPTools) != 0 || len(loaded.DenyMCPTools) != 1 {
		t.Fatalf("permissions.yaml = (%+v, %v)", loaded, err)
	}

	// The same row is now the deny rule; removing it asks first and offers a
	// move back to allow.
	p2 := &scriptDialogs{picks: []pickAnswer{{7, 0}, {0, 0}}, confirms: []bool{true}}
	res, err = mcpRouter(f, p2).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "removed deny MCP tool mcp__git__status (this project · permissions.yaml)" {
		t.Fatalf("remove = (%+v, %v)", res, err)
	}
	if acts := p2.items[1]; len(acts) != 2 || acts[1].Label != "Move to allow" {
		t.Errorf("actions on a deny row = %+v", acts)
	}
	if len(p2.questions) != 1 || !strings.Contains(p2.questions[0], `Remove the deny MCP tool "mcp__git__status"`) {
		t.Errorf("questions = %q", p2.questions)
	}
	if dec, _ := f.auth.EvaluateMCPTool(mcpAllowStatus, mcpAllowStatus); dec != agent.DecisionAsk {
		t.Errorf("after removal, decision = %s, want ask", dec)
	}
}

func TestPermissionsMCPDirectKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := mcpPermsFixture(t)
	p := &scriptDialogs{picks: []pickAnswer{{7, 'm'}}}
	res, err := mcpRouter(f, p).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "moved MCP tool mcp__git__status from allow to deny (this project · permissions.yaml)" {
		t.Fatalf("m = (%+v, %v)", res, err)
	}
	p2 := &scriptDialogs{picks: []pickAnswer{{7, 'd'}}, confirms: []bool{true}}
	res, err = mcpRouter(f, p2).Dispatch(ctx, "/permissions")
	if err != nil || res.Output != "removed deny MCP tool mcp__git__status (this project · permissions.yaml)" {
		t.Fatalf("d = (%+v, %v)", res, err)
	}
}

func TestPermissionsMCPRepositoryRuleAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	f := mcpPermsFixture(t)
	before := readTextFile(t, f.permFn)
	p := &scriptDialogs{picks: []pickAnswer{{8, 0}}}
	res, err := mcpRouter(f, p).Dispatch(ctx, "/permissions")
	want := mcpDenyRevert + " comes from the repository's .kode.yaml; edit that file to change it"
	if err != nil || res.Output != want {
		t.Fatalf("= (%+v, %v), want %q", res, err, want)
	}
	if after := readTextFile(t, f.permFn); after != before {
		t.Errorf("permissions.yaml changed: %s", after)
	}

	for _, tc := range []struct {
		name     string
		picks    []pickAnswer
		confirms []bool
	}{
		{"escape at the actions", []pickAnswer{{7, 0}}, nil},
		{"no at the question", []pickAnswer{{7, 0}, {0, 0}}, []bool{false}},
	} {
		p := &scriptDialogs{picks: tc.picks, confirms: tc.confirms}
		res, err := mcpRouter(f, p).Dispatch(ctx, "/permissions")
		if err != nil || res.Output != "cancelled" {
			t.Errorf("%s: = (%+v, %v), want cancelled", tc.name, res, err)
		}
	}
	if dec, _ := f.auth.EvaluateMCPTool(mcpAllowStatus, mcpAllowStatus); dec != agent.DecisionAllow {
		t.Errorf("decision = %s, want the rule still allowed", dec)
	}
}

func TestPermissionsMCPEditTheFileCannotMake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		picks    []pickAnswer
		confirms []bool
	}{
		{"remove", []pickAnswer{{5, 0}, {0, 0}}, []bool{true}},
		{"move", []pickAnswer{{5, 'm'}, {0, 0}}, nil},
	} {
		f := mcpPermsFixture(t)
		// The session's allow list holds mcp__git__commit from config.yaml,
		// while the file on disk does not list it.
		p := &scriptDialogs{picks: tc.picks, confirms: tc.confirms}
		_, err := mcpRouter(f, p).Dispatch(ctx, "/permissions")
		if err == nil || !strings.Contains(err.Error(), `"mcp__git__commit" is not in allow_mcp_tools of `+f.globalPath) {
			t.Errorf("%s: /permissions = %v, want the missing tool named with the file", tc.name, err)
		}
		if dec, _ := f.auth.EvaluateMCPTool(mcpAllowCommit, mcpAllowCommit); dec != agent.DecisionAllow {
			t.Errorf("%s: decision = %s, want the rule still in force", tc.name, dec)
		}
	}
}
