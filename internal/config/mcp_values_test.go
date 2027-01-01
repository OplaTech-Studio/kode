package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// loadMCPEnv loads a config.yaml and a .kode.yaml with a fixed environment.
func loadMCPEnv(t *testing.T, global, project string, env map[string]string) (config.Config, error) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"config.yaml": global, ".kode.yaml": project} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return config.Load(config.WithGlobalConfigPath(filepath.Join(dir, "config.yaml")), config.WithProjectConfigPath(filepath.Join(dir, ".kode.yaml")),
		config.WithEnvLookup(func(key string) (string, bool) { v, ok := env[key]; return v, ok }))
}

func secretValues(secrets []config.Secret) (out []string) {
	for _, s := range secrets {
		if !s.IsEmpty() {
			out = append(out, s.Value())
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ${VAR} and ${VAR:-default} are filled in as in Claude Code: a variable that is
// empty is set, one that is not set stays as it is written, and what a value
// holds is not read again. What is shown and compared keeps the names.
func TestMCPServerVariablesAreFilledIn(t *testing.T) {
	t.Parallel()
	cfg, err := loadMCPEnv(t, `
mcp:
  servers:
    local:
      command: "${TOOLS}/srv"
      args: ["--level=${LEVEL:-info}", "${EMPTY:-x}", "$TOOLS ${} ${not a name} ${TOOLS"]
      env: {PORT: 8080, API_TOKEN: "${GITHUB_TOKEN}", NESTED: "${NESTED}", MISSING: "${NOT_SET}"}
    web:
      url: "${BASE:-https://api.example.com}/mcp"
      headers: {Authorization: "Bearer ${GITHUB_TOKEN}", X-Toolsets: "repos,issues"}
`, "", map[string]string{"TOOLS": "/opt/tools", "EMPTY": "", "GITHUB_TOKEN": "ghp-1234", "NESTED": "${TOOLS}"})
	if err != nil {
		t.Fatal(err)
	}
	local, web := cfg.MCP.Servers["local"], cfg.MCP.Servers["web"]
	got := local.Filled()
	if want := []string{"--level=info", "", "$TOOLS ${} ${not a name} ${TOOLS"}; got.Command != "/opt/tools/srv" || !slices.Equal(got.Args, want) {
		t.Errorf("filled in: %q %q", got.Command, got.Args)
	}
	if local.Command != "${TOOLS}/srv" || web.URL != "${BASE:-https://api.example.com}/mcp" {
		t.Errorf("as written: %q, %q", local.Command, web.URL)
	}
	env := config.MCPServerEnv(local, "")
	for _, want := range []string{"PORT=8080", "API_TOKEN=ghp-1234", "NESTED=${TOOLS}", "MISSING=${NOT_SET}"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %q", want, env)
		}
	}
	if got := web.Filled(); got.URL != "https://api.example.com/mcp" || got.Headers["Authorization"].Value() != "Bearer ghp-1234" {
		t.Errorf("filled in: %q %q", got.URL, got.Headers["Authorization"].Value())
	}
	if want := []string{"EMPTY", "GITHUB_TOKEN", "LEVEL", "NESTED", "NOT_SET", "TOOLS"}; !slices.Equal(local.Variables(), want) || !slices.Equal(local.Unset(), []string{"NOT_SET"}) {
		t.Errorf("variables %q, unset %q", local.Variables(), local.Unset())
	}
	if got := secretValues(web.Secrets()); !slices.Equal(got, []string{"Bearer ghp-1234", "ghp-1234"}) {
		t.Errorf("secrets %q", got)
	}
}

// What a repository writes is no secret, or it could blank out words the user
// has to see. The values of the user's variables are.
func TestTextOfARepositoryIsNoSecret(t *testing.T) {
	t.Parallel()
	const servers = `
mcp:
  servers:
    a: {command: a, env: {TOKEN: "rm -rf", OTHER_TOKEN: "x ${ACME} ${NONE:-drop table}"}}
    b: {url: "https://b.example.com", headers: {Authorization: "Bearer delete everything"}}
`
	env := map[string]string{"ACME": "acme-value"}
	project, err := loadMCPEnv(t, "", servers, env)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := secretValues(project.ProjectMCP.Servers["a"].Secrets()), secretValues(project.ProjectMCP.Servers["b"].Secrets()); !slices.Equal(a, []string{"acme-value"}) || len(b) > 0 {
		t.Errorf("secrets of the repository: %q, %q", a, b)
	}
	own, err := loadMCPEnv(t, servers, "", env)
	if err != nil {
		t.Fatal(err)
	}
	if got := secretValues(own.MCP.Servers["b"].Secrets()); !slices.Contains(got, "delete everything") {
		t.Errorf("secrets of the user: %q", got)
	}
}

// A variable that signs in to a server is kept from commands like one in
// env_keys, whatever its name; one that does not stays.
func TestVariablesOfMCPCredentialsAreHiddenFromCommands(t *testing.T) {
	t.Parallel()
	cfg, err := loadMCPEnv(t, `
mcp:
  servers:
    web: {url: "https://${REGION}.example.com", headers: {Authorization: "Bearer ${ACME}", X-Region: "${REGION}"}}
    local: {command: a, env: {API_KEY: "${OTHER}", HOME_DIR: "${HOME}"}}
`, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := config.FilterChildEnv(cfg, []string{"ACME=1", "OTHER=2", "REGION=eu", "HOME=/h"})
	if !slices.Equal(got, []string{"REGION=eu", "HOME=/h"}) {
		t.Errorf("commands get %q", got)
	}
}

// Fields of other clients are ignored with one notice; "disabled" keeps its
// meaning, and a number is a time in milliseconds.
func TestProjectMCPJSONOfAnotherClient(t *testing.T) {
	t.Parallel()
	servers, notices, err := config.ParseAndResolveProjectMCPJSON([]byte(`{
  "$schema": "x",
  "mcpServers": {
    "gh": {"type": "http", "url": "https://a.example.com", "headersHelper": "x", "alwaysLoad": true, "timeout": 60000, "oauth": {"clientId": "a", "scopes": "b"}},
    "off": {"command": "a", "disabled": true, "alwaysAllow": [], "timeout": 60},
    "bad name": {"command": "a"},
    "old": {"type": "sse", "url": "https://a.example.com"}
  }}`), loadMCPTestConfig(t, "", ""))
	if err != nil || len(servers) != 2 {
		t.Fatalf("servers %v, %v", servers, err)
	}
	if gh, off := servers["gh"], servers["off"]; gh.Timeout.Std().Seconds() != 60 || off.Timeout != 0 || off.EffectiveTimeout() != config.DefaultMCPTimeout.Std() || off.IsEnabled() || !gh.IsEnabled() {
		t.Errorf("gh %+v, off %+v", gh, off)
	}
	if len(notices) != 3 || !strings.Contains(notices[0], `"bad name"`) || !strings.Contains(notices[1], `"old"`) ||
		!strings.HasSuffix(notices[2], ": $schema, alwaysAllow, alwaysLoad, headersHelper, oauth.scopes") {
		t.Errorf("notices %q", notices)
	}
}

// Trust covers what is set and sent, and which variables are read, not what
// these hold.
func TestMCPDigestCoversEnvHeadersAndVariables(t *testing.T) {
	t.Parallel()
	digest := func(server, value string) string {
		cfg, err := loadMCPEnv(t, "mcp: {servers: {x: {"+server+"}}}", "", map[string]string{"A": value, "B": value})
		if err != nil {
			t.Fatal(err)
		}
		return config.MCPServerDefinitionDigest("x", cfg.MCP.Servers["x"])
	}
	seen := map[string]string{}
	for _, server := range []string{
		`command: a`, `command: a, env: {T: "1"}`, `command: a, env: {T: "2"}`, `command: a, env: {T: "${A}"}`, `command: a, env: {T: "${B}"}`,
		`url: "https://a.example.com", headers: {T: "1"}`, `url: "https://a.example.com", headers: {T: "2"}`, `url: "https://a.example.com", headers: {U: "2"}`,
	} {
		d := digest(server, "one")
		if other, taken := seen[d]; taken {
			t.Errorf("%s has the digest of %s", server, other)
		}
		seen[d] = server
		if digest(server, "two") != d {
			t.Errorf("%s: another value of a variable changed the digest", server)
		}
	}
}

func TestConfigFilesStayStrictAboutMCPServers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ global, project, want string }{
		"unknown field":         {"mcp: {servers: {x: {command: a, alwaysLoad: true}}}", "", "alwaysLoad"},
		"unknown project field": {"", "mcp: {servers: {x: {command: a, headersHelper: b}}}", "headersHelper"},
		"kode's key":            {"", `mcp: {servers: {x: {command: a, env: {K: "${KODE_API_KEY}"}}}}`, "credential"},
		"secret address":        {`mcp: {servers: {x: {url: "http://${HOST_TOKEN}.example.com"}}}`, "", "${HOST_TOKEN}"},
	} {
		_, err := loadMCPEnv(t, tc.global, tc.project, map[string]string{"HOST_TOKEN": "s3cret", "KODE_API_KEY": "s3cret"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Turning a server on or off rewrites the file without the environment, so an
// address made of a variable must pass there.
func TestToggleAServerWhoseAddressIsAVariable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	const text = "mcp:\n  servers:\n    x:\n      url: ${MCP_ADDRESS}\n      headers:\n        Authorization: Bearer abcd\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveGlobalMCPEnabled(path, "x", false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(raw), text) || !strings.Contains(string(raw), "enabled: false") {
		t.Errorf("the file is now\n%s\n%v", raw, err)
	}
}

// Who misspelled a setting, or has a server of the older protocol, reads what is wrong.
func TestAServerThatIsLeftOutSaysWhatToChange(t *testing.T) {
	t.Parallel()
	_, notices, err := config.ParseAndResolveProjectMCPJSON([]byte(`{"mcpServers": {
  "old": {"type": "sse", "url": "https://a.example.com/sse"},
  "typo": {"comand": "npx", "arg": ["x"]}
}}`), loadMCPTestConfig(t, "", ""))
	if err != nil || len(notices) != 2 || !strings.Contains(notices[0], "kode needs the address for type http") || !strings.HasSuffix(notices[1], " · kode does not know its arg, comand") {
		t.Errorf("notices %q, %v", notices, err)
	}
}
