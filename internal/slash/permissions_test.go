package slash_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

// authPerms is slash.PermissionController over a real Authorizer, with the
// modes named as agent spells them.
type authPerms struct{ auth *agent.Authorizer }

func (a authPerms) Mode() string      { return string(a.auth.Mode()) }
func (a authPerms) CycleMode() string { return string(a.auth.CycleMode()) }
func (a authPerms) Modes() []string   { return []string{"default", "acceptEdits", "auto", "plan"} }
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

type fakeTrust struct {
	t       slash.RemoteTrust
	revoked bool
}

func (f *fakeTrust) RemoteTrust() (slash.RemoteTrust, error) { return f.t, nil }
func (f *fakeTrust) RevokeRemoteTrust() error {
	f.revoked, f.t.Trusted = true, false
	return nil
}

type permsFixture struct {
	auth               *agent.Authorizer
	globalPath, permFn string
	trust              *fakeTrust
}

func newPermsFixture(t *testing.T) permsFixture {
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
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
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
	})
	if err != nil {
		t.Fatal(err)
	}
	f.auth = auth
	return f
}

func (f permsFixture) router(picker slash.SessionPicker) *slash.Router {
	return slash.NewRouter(slash.Options{Permissions: authPerms{f.auth}, RemoteTrust: f.trust, Picker: picker})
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
