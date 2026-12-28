package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// readCall is one call of a read-only tool that would reach the denied file.
type readCall struct {
	args    string
	refused bool // the path argument itself names the file or its directory
}

// deniedReadCalls holds, for every read-only tool that returns workspace
// content, the calls that must not return a file under deny_paths.
var deniedReadCalls = map[string][]readCall{
	"read_file": {
		{`{"path":"secrets/hidden_zebra.go"}`, true},
		{`{"path":"link.go"}`, true},
		{`{"path":"pkg/a.go"}`, false},
	},
	"grep": {
		{`{"pattern":"zebra"}`, false},
		{`{"pattern":"zebra","path":"secrets"}`, true},
		{`{"pattern":"zebra","path":"link.go"}`, true},
	},
	"glob": {
		{`{"pattern":"**/*"}`, false},
		{`{"pattern":"*","path":"secrets"}`, true},
	},
	"read_outline": {
		{`{"path":"."}`, false},
		{`{"path":"secrets"}`, true},
		{`{"path":"secrets/hidden_zebra.go"}`, true},
		{`{"path":"link.go"}`, true},
		{`{"path":"pkg/a.go"}`, false},
	},
	"semantic_search": {
		{`{"query":"ZebraVault"}`, false},
		{`{"query":"zebra","path":"secrets"}`, true},
	},
	"lsp_query": {
		{`{"action":"diagnostics","path":"secrets/hidden_zebra.go"}`, true},
		{`{"action":"diagnostics","path":"link.go"}`, true},
	},
}

// readOnlyWithoutWorkspaceFiles says why a read-only tool needs no row above.
var readOnlyWithoutWorkspaceFiles = map[string]string{
	"artifact_read": "reads the artifacts kode keeps under its home",
	"ask_user":      "asks the user",
	"bash_output":   "returns the output of the agent's own background commands, which the shell rules cover",
	"memory_search": "returns stored facts",
	"skill":         "returns an installed skill's instructions, chosen by name",
	"tool_search":   "returns the schemas of tools",
	"web_fetch":     "reads the web",
	"web_search":    "reads the web",
}

// deniedZebraApp is kode wired as at startup over a repository whose secrets/
// directory is denied, with a link to the denied file beside it and another
// that poses as the rules of the pkg directory.
func deniedZebraApp(t *testing.T) *app {
	t.Helper()
	return deniedZebraAppWith(t, "", nil)
}

// deniedZebraAppWith adds extra to the user's config and runs commands with run.
func deniedZebraAppWith(t *testing.T, extra string, run tools.CommandRunner) *app {
	t.Helper()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	// lsp_query must refuse before it needs a server, and no test may start one.
	userConfig, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for full, content := range map[string]string{
		filepath.Join(homeDir, "config.yaml"):                string(userConfig) + "lsp:\n  enabled: false\n" + extra,
		filepath.Join(repoDir, ".git", "HEAD"):               "ref: refs/heads/main\n",
		filepath.Join(repoDir, ".kode.yaml"):                 "permissions:\n  deny_paths: [\"secrets/\"]\n",
		filepath.Join(repoDir, "main.go"):                    "package main\n\nfunc main() {}\n",
		filepath.Join(repoDir, "pkg", "a.go"):                "package pkg\n\nfunc A() {}\n",
		filepath.Join(repoDir, "secrets", "hidden_zebra.go"): "package secrets\n\nfunc ZebraVault() string { return \"zebra-material\" }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"link.go":       filepath.Join("secrets", "hidden_zebra.go"),
		"pkg/AGENTS.md": filepath.Join("..", "secrets", "hidden_zebra.go"),
	} {
		if err := os.Symlink(target, filepath.Join(repoDir, link)); err != nil {
			t.Fatal(err)
		}
	}
	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir, CommandRunner: run})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}
	return inst
}

func checkDeniedReadCall(t *testing.T, reg *tools.Registry, tool string, call readCall) {
	t.Helper()
	out, err := reg.Execute(context.Background(), tool, json.RawMessage(call.args))
	if err != nil {
		t.Fatalf("%s %s: %v", tool, call.args, err)
	}
	leaked := strings.Contains(out.Content, "zebra-material") || strings.Contains(out.Content, "func ZebraVault")
	switch {
	case call.refused:
		if leaked || !out.IsError || !strings.Contains(out.Content, "deny") {
			t.Errorf("%s %s was not refused: %q", tool, call.args, out.Content)
		}
	case leaked || out.IsError || strings.Contains(out.Content, "hidden_zebra"):
		t.Errorf("%s %s: error = %v, result %q", tool, call.args, out.IsError, out.Content)
	}
}

// Every tool that returns workspace content applies the read rules. A new
// read-only tool fails here until it has a row or a reason.
func TestReadOnlyToolsHonorDenyPaths(t *testing.T) {
	t.Parallel()
	reg := deniedZebraApp(t).Tools
	readOnly := func(name string) bool {
		risk, _ := reg.Risk(name, json.RawMessage(`{}`))
		return risk == tools.RiskReadOnly
	}

	for _, spec := range reg.Specs() {
		calls, listed := deniedReadCalls[spec.Name]
		if !listed && readOnly(spec.Name) && readOnlyWithoutWorkspaceFiles[spec.Name] == "" {
			t.Errorf("read-only tool %s has no call in deniedReadCalls and no reason in readOnlyWithoutWorkspaceFiles", spec.Name)
		}
		for _, call := range calls {
			checkDeniedReadCall(t, reg, spec.Name, call)
		}
	}
	for name := range deniedReadCalls {
		if !readOnly(name) {
			t.Errorf("%s is not a registered read-only tool", name)
		}
	}
}

// A rule that can never match is named at startup: its owner believes the
// files are protected.
func TestStartupWarnsAboutADenyRuleThatCannotMatch(t *testing.T) {
	t.Parallel()
	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{`data: {"choices":[{"delta":{"content":"ok"}}]}`, `data: [DONE]`}
	})
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	writeTestProviderConfig(t, homeDir, srv.URL)
	configPath := filepath.Join(homeDir, "config.yaml")
	userConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	userConfig = append(userConfig, "permissions:\n  deny_paths: [\"secrets/[a\"]\n"...)
	if err := os.WriteFile(configPath, userConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err = runApp(context.Background(), cliOptions{CWD: t.TempDir(), HomeDir: homeDir, PrintPrompt: "hi"},
		strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if !strings.Contains(stderr.String(), `"secrets/[a"`) {
		t.Errorf("stderr names no broken rule: %q", stderr.String())
	}
}

// The files of a skill open with the skill, also of one that is found when the
// conversation is cleared, and the rules hold there too.
func TestFilesOfASkillAreReadUnderTheRules(t *testing.T) {
	t.Parallel()
	inst := deniedZebraApp(t)
	dir := filepath.Join(inst.Workspace.HomeDir, "skills", "late")
	for name, content := range map[string]string{"SKILL.md": "Read guide.md\n", "guide.md": "the guide\n", "secrets/a.go": "zebra-material\n"} {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	guide := json.RawMessage(fmt.Sprintf(`{"path":%q}`, filepath.Join(dir, "guide.md")))
	if out, err := inst.Tools.Execute(context.Background(), "read_file", guide); err != nil || !out.IsError {
		t.Errorf("before the skill is loaded: %+v, %v", out, err)
	}
	if err := inst.Skills.Reload(); err != nil {
		t.Fatal(err)
	}
	checkDeniedReadCall(t, inst.Tools, "read_file", readCall{args: string(guide)})
	checkDeniedReadCall(t, inst.Tools, "read_file", readCall{args: fmt.Sprintf(`{"path":%q}`, filepath.Join(dir, "secrets", "a.go")), refused: true})
}
