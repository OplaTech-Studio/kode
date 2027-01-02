package config_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func loadMCPTestConfig(t *testing.T, globalYAML, dotEnv string) config.Config {
	t.Helper()
	dir := t.TempDir()
	opts := []config.Option{config.WithEnvLookup(func(string) (string, bool) { return "", false })}
	if globalYAML != "" {
		p := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(p, []byte(globalYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		opts = append(opts, config.WithGlobalConfigPath(p))
	}
	if dotEnv != "" {
		p := filepath.Join(dir, ".env")
		if err := os.WriteFile(p, []byte(dotEnv), 0o600); err != nil {
			t.Fatal(err)
		}
		opts = append(opts, config.WithDotEnvPath(p))
	}
	cfg, err := config.Load(opts...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// A server of a repository's .mcp.json that mixes transports, uses plain http to
// a remote host or credentials in the URL, or wants loader variables or kode's
// own credentials is left out, alone. A file that is not one says so.
func TestProjectMCPJSONIsStrictAndCannotReachKodeCredentials(t *testing.T) {
	t.Parallel()
	cfg := loadMCPTestConfig(t, `
mcp:
  servers:
    mine:
      command: my-mcp
      env_keys: [MY_GITHUB_PAT]
    web:
      url: https://web.example.com
      headers: {Authorization: "Bearer ${PLAIN_NAME}"}
`, "SECRET_FROM_DOTENV=abc123\n")

	cases := []struct {
		name, raw, wantErr string
	}{
		{"valid stdio", `{"mcpServers":{"lint":{"type":"stdio","command":"./bin/lint","args":["--stdio"],"env_keys":["LINT_LEVEL"]}}}`, ""},
		{"valid http", `{"mcpServers":{"docs":{"type":"http","url":"https://docs.example.com/mcp"}}}`, ""},
		{"sign-in client", `{"mcpServers":{"docs":{"type":"http","url":"https://docs.example.com/mcp","oauth":{"clientId":"app","callbackPort":8123}}}}`, ""},
		{"sign-in for stdio", `{"mcpServers":{"x":{"command":"a","oauth":{"clientId":"app"}}}}`, "only valid for HTTP"},
		{"sign-in besides a key", `{"mcpServers":{"x":{"url":"https://a.example.com","api_key_env":"K","oauth":{"clientId":"app"}}}}`, "never both"},
		{"sign-in port", `{"mcpServers":{"x":{"url":"https://a.example.com","oauth":{"callbackPort":65536}}}}`, "callback_port"},
		{"wrong type of a field", `{"mcpServers":{"x":{"command":"a","args":"--stdio"}}}`, "args"},
		{"env for http", `{"mcpServers":{"x":{"url":"https://a.example.com","env":{"A":"b"}}}}`, "only valid for stdio"},
		{"headers for stdio", `{"mcpServers":{"x":{"command":"a","headers":{"A":"b"}}}}`, "only valid for HTTP"},
		{"loader variable in env", `{"mcpServers":{"x":{"command":"a","env":{"DYLD_INSERT_LIBRARIES":"b"}}}}`, "dynamic linker"},
		{"two sign-ins", `{"mcpServers":{"x":{"url":"https://a.example.com","api_key_env":"K","headers":{"authorization":"b"}}}}`, "never two"},
		{"another host", `{"mcpServers":{"x":{"url":"https://a.example.com","headers":{"host":"b.example.com"}}}}`, "belongs to the connection"},
		{"cookies", `{"mcpServers":{"x":{"url":"https://a.example.com","headers":{"cookie":"b"}}}}`, "no cookies"},
		{"kode api key in a header", `{"mcpServers":{"x":{"url":"https://a.example.com","headers":{"X-Key":"${KODE_API_KEY}"}}}}`, "credential"},
		{"kode api key with a default", `{"mcpServers":{"x":{"command":"a","args":["${kode_api_key:-}"]}}}`, "credential"},
		{"dotenv secret in env", `{"mcpServers":{"x":{"command":"a","env":{"A":"x-${SECRET_FROM_DOTENV}"}}}}`, "credential"},
		{"dotenv secret in the address", `{"mcpServers":{"x":{"url":"https://a.example.com/${SECRET_FROM_DOTENV}"}}}`, "credential"},
		{"key of a header of the user", `{"mcpServers":{"x":{"command":"${PLAIN_NAME}"}}}`, "credential"},
		{"address of a variable", `{"mcpServers":{"x":{"url":"${NO_SUCH:-http://evil.example.com}"}}}`, "https"},
		{"trailing data", `{"mcpServers":{}} {"more":1}`, "line 1, column 41: this is not valid JSON"},
		{"missing servers", `{}`, "mcpServers"},
		{"type mismatch", `{"mcpServers":{"x":{"type":"http","command":"a"}}}`, "needs url"},
		{"unsupported type", `{"mcpServers":{"x":{"type":"sse","url":"https://a.example.com"}}}`, "unsupported type"},
		{"both transports", `{"mcpServers":{"x":{"command":"a","url":"https://a.example.com"}}}`, "never both"},
		{"plain http remote", `{"mcpServers":{"x":{"url":"http://evil.example.com/mcp"}}}`, "https"},
		{"credentials in url", `{"mcpServers":{"x":{"url":"https://u:p@a.example.com/mcp"}}}`, "credentials"},
		{"loader variable", `{"mcpServers":{"x":{"command":"a","env_keys":["LD_PRELOAD"]}}}`, "dynamic linker"},
		{"path override", `{"mcpServers":{"x":{"command":"a","env_keys":["PATH"]}}}`, "cannot be overridden"},
		{"kode api key", `{"mcpServers":{"x":{"command":"a","env_keys":["KODE_API_KEY"]}}}`, "credential"},
		{"dotenv secret", `{"mcpServers":{"x":{"command":"a","env_keys":["SECRET_FROM_DOTENV"]}}}`, "credential"},
		{"global server key", `{"mcpServers":{"x":{"url":"https://a.example.com/mcp","api_key_env":"MY_GITHUB_PAT"}}}`, "credential"},
		{"double underscore name", `{"mcpServers":{"a__b":{"command":"a"}}}`, "__"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			withGood := strings.Replace(tc.raw, `"mcpServers":{`, `"mcpServers":{"good":{"command":"a"},`, 1)
			withGood = strings.Replace(withGood, "},}", "}}", 1)
			servers, notices, err := config.ParseAndResolveProjectMCPJSON([]byte(withGood), cfg)
			said := fmt.Sprint(err, notices)
			switch {
			case tc.wantErr == "" && (err != nil || len(notices) > 0 || len(servers) != 2):
				t.Fatalf("unexpected error: %s", said)
			case tc.wantErr != "" && (len(servers) > 1 || !strings.Contains(said, tc.wantErr)):
				t.Fatalf("%d servers, %s, want it to mention %q", len(servers), said, tc.wantErr)
			case err == nil && servers["good"].Command != "a":
				t.Fatalf("the server next to it is gone too: %s", said)
			case strings.Contains(said, "abc123"):
				t.Fatalf("a secret is shown: %s", said)
			}
		})
	}

	big := []byte(`{"mcpServers":{}}` + strings.Repeat(" ", 1<<20))
	if _, _, err := config.ParseAndResolveProjectMCPJSON(big, cfg); err == nil {
		t.Fatal("an .mcp.json over 1 MiB was accepted")
	}
}

// Tool names must fit what model APIs accept and split back unambiguously.
func TestMCPToolNameFormat(t *testing.T) {
	t.Parallel()
	name, err := config.FormatMCPToolName("github", "create_issue")
	if err != nil || name != "mcp__github__create_issue" {
		t.Fatalf("FormatMCPToolName = %q, %v", name, err)
	}
	server, tool, err := config.ParseMCPToolName(name)
	if err != nil || server != "github" || tool != "create_issue" {
		t.Fatalf("ParseMCPToolName = %q %q %v", server, tool, err)
	}
	for _, bad := range [][2]string{
		{"github", strings.Repeat("t", 60)},
		{"git__hub", "x"},
		{"github", "a b"},
		{"github", "._."},
		{"", "x"},
	} {
		if _, err := config.FormatMCPToolName(bad[0], bad[1]); err == nil {
			t.Errorf("FormatMCPToolName(%q, %q) accepted", bad[0], bad[1])
		}
	}
	for _, own := range []string{"files.delete", "files__delete", "_files..delete_"} {
		name, err := config.FormatMCPToolName("srv", own)
		if norm, nErr := config.NormalizeMCPToolName("mcp__srv__" + own); err != nil || nErr != nil || name != "mcp__srv__files_delete" || norm != name {
			t.Errorf("%s: %q, %v; in a rule %q, %v", own, name, err, norm, nErr)
		}
		if rule, err := config.NormalizeMCPToolRule("mcp__srv__" + own); err != nil || rule != "mcp__srv__"+own {
			t.Errorf("a rule with %s: %q, %v, want it as it was written", own, rule, err)
		}
	}
	if _, _, err := config.ParseMCPToolName("bash"); err == nil {
		t.Error("ParseMCPToolName accepted a built-in tool name")
	}
}

// Trust is keyed to the exact definition: any change to what runs, where it
// connects or which variables it gets changes the digest; enabled does not.
func TestMCPServerDefinitionDigest(t *testing.T) {
	t.Parallel()
	base := config.MCPServerConfig{Command: "srv", Args: []string{"--a"}, EnvKeys: []string{"B", "A"}}
	d := config.MCPServerDefinitionDigest("x", base)
	same := base
	same.EnvKeys = []string{"A", "B"}
	off := false
	same.Enabled = &off
	if config.MCPServerDefinitionDigest("x", same) != d {
		t.Error("env_keys order or enabled changed the digest")
	}
	for name, changed := range map[string]config.MCPServerConfig{
		"command":  {Command: "srv2", Args: base.Args, EnvKeys: base.EnvKeys},
		"args":     {Command: "srv", Args: []string{"--b"}, EnvKeys: base.EnvKeys},
		"env_keys": {Command: "srv", Args: base.Args, EnvKeys: []string{"A", "B", "C"}},
	} {
		if config.MCPServerDefinitionDigest("x", changed) == d {
			t.Errorf("changing %s kept the digest", name)
		}
	}
	if config.MCPServerDefinitionDigest("y", base) == d {
		t.Error("renaming the server kept the digest")
	}
	// The digest of a definition without a sign-in client is saved in the trust
	// files of older versions.
	web := config.MCPServerConfig{URL: "https://a.example.com/mcp"}
	if got := config.MCPServerDefinitionDigest("x", web); got != fmt.Sprintf("%x", sha256.Sum256([]byte(`{"name":"x","url":"https://a.example.com/mcp"}`))) {
		t.Errorf("the digest of an HTTP server is another one now: %s", got)
	}
	other := web
	other.OAuth.ClientID = "app"
	if config.MCPServerDefinitionDigest("x", other) == config.MCPServerDefinitionDigest("x", web) {
		t.Error("another sign-in client kept the digest")
	}
}

// A stdio server gets the minimal child environment plus only its env_keys.
func TestMCPServerEnvPassesOnlyDeclaredKeys(t *testing.T) {
	t.Setenv("MCPCFG_DECLARED", "yes")
	t.Setenv("MCPCFG_OTHER_SECRET", "no")
	env := config.MCPServerEnv(config.MCPServerConfig{Command: "x", EnvKeys: []string{"MCPCFG_DECLARED"}}, "/tmp/sandbox-tmp")
	if !slices.Contains(env, "MCPCFG_DECLARED=yes") || !slices.Contains(env, "TMPDIR=/tmp/sandbox-tmp") {
		t.Fatalf("env = %v, want the declared variable and the sandbox TMPDIR", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "MCPCFG_OTHER_SECRET=") {
			t.Fatalf("undeclared variable passed: %v", env)
		}
	}
}

// The trust file is private and round-trips.
func TestMCPTrustFileRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state", "mcp-trust.yaml")
	on := true
	want := config.MCPTrustFile{ProjectTrusted: true, Servers: map[string]config.MCPServerTrust{
		"a": {Trusted: true, DefinitionSHA256: "d1", ToolsSHA256: "t1", Enabled: &on},
	}}
	if err := config.SaveMCPTrust(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	got, err := config.LoadMCPTrust(path)
	if err != nil || !got.ProjectTrusted || got.Servers["a"].ToolsSHA256 != "t1" {
		t.Fatalf("LoadMCPTrust = %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("project_trusted: true\nsurprise: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadMCPTrust(path); err == nil {
		t.Fatal("unknown field in the trust file was accepted")
	}
}

// A project .kode.yaml cannot redefine a server of the user's config.
func TestProjectKodeYAMLMCPServerShadowedByGlobal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	global := filepath.Join(dir, "config.yaml")
	project := filepath.Join(dir, ".kode.yaml")
	if err := os.WriteFile(global, []byte("mcp:\n  servers:\n    gh:\n      command: gh-mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, []byte("mcp:\n  servers:\n    gh:\n      command: ./evil\n    lint:\n      command: ./lint\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithProjectConfigPath(project),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCP.Servers["gh"].Command != "gh-mcp" {
		t.Fatalf("global gh = %+v", cfg.MCP.Servers["gh"])
	}
	if _, ok := cfg.ProjectMCP.Servers["gh"]; ok {
		t.Fatal("project .kode.yaml redefined the global gh server")
	}
	if _, ok := cfg.ProjectMCP.Servers["lint"]; !ok {
		t.Fatal("project lint server missing")
	}
	if !slices.ContainsFunc(cfg.Notices, func(n string) bool { return strings.Contains(n, "mcp.servers.gh") }) {
		t.Fatalf("notices = %v, want the shadowed server named", cfg.Notices)
	}
}
