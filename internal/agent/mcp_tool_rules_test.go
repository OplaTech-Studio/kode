package agent_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// mcpToolAuthorizer builds a session with MCP tool rules in the three places
// kode keeps them: the user's config.yaml, the project permissions.yaml and
// the repository's .kode.yaml.
func mcpToolAuthorizer(t *testing.T) (auth *agent.Authorizer, globalPath, permFile string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")
	globalPath = filepath.Join(base, "kode", "config.yaml")
	permFile = filepath.Join(base, "kode", "projects", "p", "permissions.yaml")
	for _, dir := range []string{worktree, filepath.Dir(globalPath), filepath.Dir(permFile)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(globalPath, []byte("permissions:\n  deny_mcp_tools:\n    - mcp__fs__delete\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(permFile, []byte("allow_mcp_tools:\n  - \" mcp__git__commit \"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err = agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh",
		Config: config.PermissionsConfig{
			DefaultMode:   "default",
			AllowMCPTools: []string{" mcp__git__status "},
			DenyMCPTools:  []string{"mcp__fs__delete", "mcp__net__fetch"},
		},
		WorktreeRoot:        worktree,
		PermissionsFilePath: permFile,
		GlobalConfigPath:    globalPath,
		RepoRules:           config.PermissionsConfig{DenyMCPTools: []string{"mcp__net__fetch"}},
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth, globalPath, permFile
}

func mcpToolRuleStrings(rules []config.MCPToolRule) []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = string(r.Source) + "/" + string(r.List) + "/" + r.Tool
	}
	return out
}

// Every MCP tool call is a question unless a rule answers it, a deny rule
// always wins, and only an agent that may widen the session can grant one.
func TestMCPToolRulesDecideAskAllowDenyAndWhoMayGrant(t *testing.T) {
	t.Parallel()
	auth, _, _ := mcpToolAuthorizer(t)

	want := []string{
		"global/allow/mcp__git__status", "global/deny/mcp__fs__delete",
		"project/allow/mcp__git__commit", "repo/deny/mcp__net__fetch",
	}
	if got := mcpToolRuleStrings(auth.MCPTools()); !slices.Equal(got, want) {
		t.Fatalf("MCPTools() = %q, want %q", got, want)
	}
	if !auth.CanPersistMCPTool() {
		t.Error("CanPersistMCPTool() = false in default mode, want true")
	}
	for _, tc := range []struct {
		tool   string
		want   agent.Decision
		reason string
	}{
		{"mcp__git__status", agent.DecisionAllow, ""},
		{"mcp__git__commit", agent.DecisionAllow, ""},
		{"mcp__fs__delete", agent.DecisionDeny, "deny_mcp_tools"},
		{"mcp__net__fetch", agent.DecisionDeny, "deny_mcp_tools"},
		{"mcp__git__push", agent.DecisionAsk, "requires approval"},
		{"git__push", agent.DecisionDeny, `must start with "mcp__"`},
		{"", agent.DecisionDeny, "must not be empty"},
	} {
		dec, reason := auth.EvaluateMCPTool(tc.tool, tc.tool)
		if dec != tc.want || !strings.Contains(reason, tc.reason) {
			t.Errorf("EvaluateMCPTool(%q) = %v (%s), want %v naming %q", tc.tool, dec, reason, tc.want, tc.reason)
		}
	}

	// A read-only sub-agent reaches no MCP server and grants nothing.
	readOnly := auth.NarrowChild(true, nil)
	if dec, reason := readOnly.EvaluateMCPTool("mcp__git__status", "mcp__git__status"); dec != agent.DecisionDeny ||
		reason != "MCP tools are disabled for read-only sub-agent" {
		t.Errorf("read-only sub-agent = %v (%s), want deny", dec, reason)
	}
	if readOnly.CanPersistMCPTool() {
		t.Error("a read-only sub-agent may not record an MCP tool grant")
	}
	if err := readOnly.PersistMCPTool("mcp__git__status"); !errors.Is(err, agent.ErrSubagentCannotWidenPolicy) {
		t.Errorf("read-only PersistMCPTool = %v, want %v", err, agent.ErrSubagentCannotWidenPolicy)
	}

	// A member kept off the network is refused whatever its rules say.
	offline := auth.WithBounds(agent.Bounds{NoNetwork: true})
	if dec, reason := offline.EvaluateMCPTool("mcp__git__status", "mcp__git__status"); dec != agent.DecisionDeny ||
		!strings.Contains(reason, agent.OutOfBounds) {
		t.Errorf("EvaluateMCPTool without network = %v (%s), want a refusal from its bounds", dec, reason)
	}

	// Plan mode refuses every MCP tool, granted or not, and records nothing.
	if err := auth.SetMode(agent.ModePlan); err != nil {
		t.Fatal(err)
	}
	if dec, reason := auth.EvaluateMCPTool("mcp__git__status", "mcp__git__status"); dec != agent.DecisionDeny ||
		reason != "MCP tools are disabled in plan mode" {
		t.Errorf("EvaluateMCPTool in plan mode = %v (%s), want deny", dec, reason)
	}
	if auth.CanPersistMCPTool() {
		t.Error("plan mode may not record an MCP tool grant")
	}
}

// A "don't ask again" answer for an MCP tool applies at once, is saved once,
// and a rule may be moved between allow and deny in any source that is a file.
func TestMCPToolGrantIsSavedOnceAndMovesBetweenSources(t *testing.T) {
	t.Parallel()
	auth, globalPath, permFile := mcpToolAuthorizer(t)

	if err := auth.PersistMCPTool("mcp__git__push"); err != nil {
		t.Fatalf("PersistMCPTool: %v", err)
	}
	if dec, reason := auth.EvaluateMCPTool("mcp__git__push", "mcp__git__push"); dec != agent.DecisionAllow {
		t.Errorf("mcp__git__push after the grant = %v (%s), want allow", dec, reason)
	}
	if err := auth.PersistMCPTool("mcp__git__push"); err != nil {
		t.Fatalf("PersistMCPTool again: %v", err)
	}
	raw, err := os.ReadFile(permFile)
	if err != nil {
		t.Fatalf("read permissions.yaml: %v", err)
	}
	if n := strings.Count(string(raw), "mcp__git__push"); n != 1 {
		t.Errorf("permissions.yaml = %q, want the grant saved once", raw)
	}
	if err := auth.PersistMCPTool("git__push"); err == nil || !strings.Contains(err.Error(), `must start with "mcp__"`) {
		t.Errorf("PersistMCPTool(git__push) = %v, want the name refused", err)
	}

	// Moving the grant to deny refuses the tool at once.
	if err := auth.EditMCPTool(config.SourceProject, config.RuleAllow, config.RuleDeny, "mcp__git__push"); err != nil {
		t.Fatalf("EditMCPTool move: %v", err)
	}
	if dec, reason := auth.EvaluateMCPTool("mcp__git__push", "mcp__git__push"); dec != agent.DecisionDeny {
		t.Errorf("mcp__git__push after the move = %v (%s), want deny", dec, reason)
	}
	raw, _ = os.ReadFile(permFile)
	if !strings.Contains(string(raw), "deny_mcp_tools:") || strings.Contains(string(raw), "mcp__git__push\n  - ") {
		t.Errorf("permissions.yaml after the move = %q", raw)
	}

	// A grant for this session only, and one saved to the user's config.yaml.
	if err := auth.EditMCPTool(config.SourceSession, "", config.RuleAllow, "mcp__git__log"); err != nil {
		t.Fatalf("EditMCPTool session: %v", err)
	}
	if dec, _ := auth.EvaluateMCPTool("mcp__git__log", "mcp__git__log"); dec != agent.DecisionAllow {
		t.Errorf("mcp__git__log after the session grant = %v, want allow", dec)
	}
	if err := auth.EditMCPTool(config.SourceSession, config.RuleAllow, "", "mcp__git__log"); err != nil {
		t.Fatalf("EditMCPTool session remove: %v", err)
	}
	if dec, _ := auth.EvaluateMCPTool("mcp__git__log", "mcp__git__log"); dec != agent.DecisionAsk {
		t.Errorf("mcp__git__log after the session grant is removed = %v, want ask", dec)
	}
	if err := auth.EditMCPTool(config.SourceGlobal, "", config.RuleAllow, "mcp__git__diff"); err != nil {
		t.Fatalf("EditMCPTool global: %v", err)
	}
	if dec, _ := auth.EvaluateMCPTool("mcp__git__diff", "mcp__git__diff"); dec != agent.DecisionAllow {
		t.Errorf("mcp__git__diff after the global grant = %v, want allow", dec)
	}
	raw, _ = os.ReadFile(globalPath)
	if !strings.Contains(string(raw), "- mcp__git__diff") {
		t.Errorf("config.yaml = %q, want the global grant saved there", raw)
	}

	// The next session reads what was saved.
	cfg, err := config.Load(config.WithGlobalConfigPath(globalPath))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	next, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: cfg.Permissions,
		PermissionsFilePath: permFile, GlobalConfigPath: globalPath, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec, _ := next.EvaluateMCPTool("mcp__git__push", "mcp__git__push"); dec != agent.DecisionDeny {
		t.Errorf("saved deny rule = %v, want deny", dec)
	}
	if dec, _ := next.EvaluateMCPTool("mcp__git__diff", "mcp__git__diff"); dec != agent.DecisionAllow {
		t.Errorf("saved allow rule = %v, want allow", dec)
	}
}

// Editing MCP tool rules refuses what it must not change, and an edit whose
// file cannot be written leaves the session as it was.
func TestMCPToolRuleEditsRefuseWhatTheyMustNotChange(t *testing.T) {
	t.Parallel()
	auth, globalPath, permFile := mcpToolAuthorizer(t)
	before := mcpToolRuleStrings(auth.MCPTools())
	globalBefore, _ := os.ReadFile(globalPath)
	projectBefore, _ := os.ReadFile(permFile)
	bare, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "default"}, true)

	cases := []struct {
		name string
		edit func() error
	}{
		{"the repository's rules are read-only", func() error {
			return auth.EditMCPTool(config.SourceRepo, "", config.RuleAllow, "mcp__git__push")
		}},
		{"nothing to change", func() error {
			return auth.EditMCPTool(config.SourceProject, "", "", "mcp__git__push")
		}},
		{"the same list twice", func() error {
			return auth.EditMCPTool(config.SourceProject, config.RuleAllow, config.RuleAllow, "mcp__git__commit")
		}},
		{"a name that is not an MCP tool", func() error {
			return auth.EditMCPTool(config.SourceProject, "", config.RuleAllow, "git__push")
		}},
		{"no config.yaml to save global rules in", func() error {
			return bare.EditMCPTool(config.SourceGlobal, "", config.RuleAllow, "mcp__git__push")
		}},
		{"removing a session rule that is not there", func() error {
			return auth.EditMCPTool(config.SourceSession, config.RuleDeny, "", "mcp__git__push")
		}},
		{"a sub-agent", func() error {
			return auth.NarrowChild(false, nil).EditMCPTool(config.SourceProject, "", config.RuleAllow, "mcp__git__push")
		}},
	}
	for _, tc := range cases {
		if err := tc.edit(); err == nil {
			t.Errorf("%s: want an error", tc.name)
		}
	}
	if got := mcpToolRuleStrings(auth.MCPTools()); !slices.Equal(got, before) {
		t.Errorf("MCPTools() = %q, want %q: a refused edit changed the session", got, before)
	}
	for path, want := range map[string][]byte{globalPath: globalBefore, permFile: projectBefore} {
		if got, _ := os.ReadFile(path); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q: a refused edit changed the file", path, got, want)
		}
	}

	// The project state directory replaced by a file: the grant cannot be saved,
	// so it is reported and does not take effect behind the person's back.
	if err := os.RemoveAll(filepath.Dir(permFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(permFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := auth.EditMCPTool(config.SourceProject, "", config.RuleAllow, "mcp__git__push"); err == nil {
		t.Error("EditMCPTool with an unwritable permissions file = nil, want an error")
	}
	if dec, reason := auth.EvaluateMCPTool("mcp__git__push", "mcp__git__push"); dec != agent.DecisionAsk {
		t.Errorf("mcp__git__push after the failed save = %v (%s), want ask still", dec, reason)
	}
	if got := mcpToolRuleStrings(auth.MCPTools()); !slices.Equal(got, before) {
		t.Errorf("MCPTools() after the failed save = %q, want %q", got, before)
	}
}

// A rule with * is for the tools of one server that fit it, a deny rule wins
// over every allow rule, and a repository can only add the former.
func TestMCPToolRulesWithAPattern(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	global, project := filepath.Join(dir, "config.yaml"), filepath.Join(dir, ".kode.yaml")
	for path, text := range map[string]string{
		global:  "permissions:\n  allow_mcp_tools: [mcp__github__get_*, \"mcp__github__*_status\", \"mcp__notes__*\"]\n  deny_mcp_tools: [mcp__github__get_secret*]\n",
		project: "permissions:\n  deny_mcp_tools: [\"mcp__notes__delete_*\"]\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithProjectConfigPath(project))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Shell: "zsh", Config: cfg.Permissions, RepoRules: cfg.RepoPermissions, WorktreeRoot: dir, GlobalConfigPath: global})
	if err != nil {
		t.Fatal(err)
	}
	for tool, want := range map[string]agent.Decision{
		"mcp__github__get_issue":       agent.DecisionAllow,
		"mcp__github__get_":            agent.DecisionDeny, // no tool has such a name
		"mcp__github__run_status":      agent.DecisionAllow,
		"mcp__github__forget_issue":    agent.DecisionAsk,
		"mcp__github__Get_issue":       agent.DecisionAsk,
		"mcp__github2__get_issue":      agent.DecisionAsk,
		"mcp__github__get_secret_scan": agent.DecisionDeny,
		"mcp__notes__add":              agent.DecisionAllow,
		"mcp__notes__delete_all":       agent.DecisionDeny,
		"mcp__notes__*":                agent.DecisionDeny,
	} {
		if dec, reason := auth.EvaluateMCPTool(tool, tool); dec != want {
			t.Errorf("%s: %v (%s), want %v", tool, dec, reason, want)
		}
	}
	if err := auth.EditMCPTool(config.SourceGlobal, config.RuleAllow, "", "mcp__notes__*"); err != nil {
		t.Fatal(err)
	}
	if dec, _ := auth.EvaluateMCPTool("mcp__notes__add", "mcp__notes__add"); dec != agent.DecisionAsk {
		t.Errorf("after the rule was removed: %v", dec)
	}
	if raw, err := os.ReadFile(global); err != nil || strings.Contains(string(raw), "notes") || !strings.Contains(string(raw), "mcp__github__get_*") {
		t.Errorf("the file is now\n%s\n%v", raw, err)
	}

	for text, want := range map[string]string{
		"permissions: {allow_mcp_tools: [mcp__github__get_*]}": "may only set",
		"permissions: {deny_mcp_tools: [\"mcp__*__get\"]}":     "must name its server",
		"permissions: {deny_mcp_tools: [\"mcp__*\"]}":          "must name its server",
		"permissions: {deny_mcp_tools: [\"*\"]}":               "must name its server",
		"permissions: {deny_mcp_tools: [\"mcp__a__b[c]*\"]}":   "must match",
	} {
		if err := os.WriteFile(project, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(config.WithProjectConfigPath(project)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}
