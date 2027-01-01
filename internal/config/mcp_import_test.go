package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// theirs are entries as people have them, with made-up credentials. None of those may be
// seen outside of .env.
const theirs = `{
  "numStartups": 12,
  "mcpServers": {
    "github": {"type": "stdio", "command": "npx", "args": ["-y", "@modelcontextprotocol/server-github@2025.1.14"], "env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "made-up-one", "LOG_LEVEL": "debug", "PAGE": "50"}},
    "odd name": {"command": "uvx", "args": ["thing", "--api-key", "made-up-two", "--region=eu-west", "--token=made-up-three", "-H", "X-Api-Key: made-up-four"], "env": {"ENDPOINT": "http://127.0.0.1:8080/", "NOTE": "made up 5!"}},
    "remote": {"type": "http", "url": "https://mcp.example.com/s/a1b2c3d4e5f6a7b8c9d0/mcp?key=madeupsix&page=2", "headers": {"Authorization": "Bearer made-up-seven", "Accept": "application/json"}},
    "ready": {"type": "http", "url": "https://${HOST:-mcp.example.com}/mcp", "headers": {"Authorization": "Bearer ${MY_TOKEN}"}},
    "default": {"command": "x", "env": {"KEY": "${MY_KEY:-made-up-8-abcdefgh}"}},
    "old": {"type": "sse", "url": "https://example.com/sse"},
    "builtin": {"type": "sdk", "name": "ide"},
    "helper": {"type": "http", "url": "https://example.com/mcp", "headersHelper": "/bin/get made-up-nine"},
    "lines": {"command": "x", "env": {"PEM_KEY": "made-up-ten\nsecond"}},
    "made-up-a1b2c3d4e5f6g7h8": {"command": "x"},
    "both": {"command": "x made-up", "url": "https://example.com"},
    "cmd": {"command": "/opt/madeup1234567890abcdef/run"}
  },
  "projects": {"/work/app": {"history": ["made-up-eleven"], "mcpServers": {"here": {"command": "node", "args": ["server.js"]}, "github": {"command": "gh-of-the-folder"}}}, "/other": {"mcpServers": {"elsewhere": {"command": "x"}}}}
}`

func neverAKey(string) bool { return false }

func readTheirs(t *testing.T, text string) map[string]ForeignServer {
	t.Helper()
	path := filepath.Join(t.TempDir(), "theirs.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := ReadForeignServers(path, []string{"/work/app"}, "", neverAKey)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]ForeignServer{}
	for _, s := range list {
		out[s.Name] = s
	}
	return out
}

// shownOf is all that kode could show of a server.
func shownOf(s ForeignServer) string {
	node, err := foreignServerNode(s.Entry)
	if err != nil {
		return err.Error()
	}
	var text strings.Builder
	for _, n := range node.Content {
		for _, c := range append(n.Content, n) {
			text.WriteString(c.Value + "\n")
		}
	}
	return s.Name + "\n" + s.Why + "\n" + text.String()
}

func TestForeignServersLoseTheirCredentials(t *testing.T) {
	t.Parallel()
	got := readTheirs(t, theirs)
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, []string{"(hidden)", "both", "builtin", "cmd", "default", "github", "helper", "here", "lines", "odd-name", "old", "ready", "remote"}) {
		t.Errorf("servers %q", names)
	}
	for name, s := range got {
		if shown := shownOf(s); strings.Contains(shown, "made-up") || strings.Contains(shown, "madeup") || strings.Contains(shown, "made up") || strings.Contains(shown, "a1b2c3") {
			t.Errorf("%s shows a credential:\n%s", name, shown)
		}
	}
	for name, why := range map[string]string{
		"(hidden)": "its name", "builtin": "starts it itself", "old": "SSE", "helper": "makes its headers", "default": "a variable and what may be",
		"lines": "line breaks", "both": "its command", "cmd": "its command",
	} {
		if !strings.Contains(got[name].Why, why) {
			t.Errorf("%s is left out because %q, want %q", name, got[name].Why, why)
		}
	}
	for _, name := range []string{"github", "here", "odd-name", "ready", "remote"} {
		if got[name].Why != "" {
			t.Errorf("%s is left out: %s", name, got[name].Why)
		}
	}
	if s := got["github"]; !s.Here || s.Entry.Command != "gh-of-the-folder" {
		t.Errorf("that of the folder does not count first: %+v", s)
	}
	odd := got["odd-name"].Entry
	if want := []string{"thing", "--api-key", "${KODE_MCP_ODD_NAME_API_KEY}", "--region=${KODE_MCP_ODD_NAME_REGION}", "--token=${KODE_MCP_ODD_NAME_TOKEN}", "-H", "X-Api-Key: ${KODE_MCP_ODD_NAME_X_API_KEY}"}; !slices.Equal(odd.Args, want) {
		t.Errorf("args %q\nwant %q", odd.Args, want)
	}
	if env := odd.SetEnv; env["ENDPOINT"].Value() != "http://127.0.0.1:8080/" || env["NOTE"].Value() != "${KODE_MCP_ODD_NAME_NOTE}" {
		t.Errorf("env %q, %q", env["ENDPOINT"].Value(), env["NOTE"].Value())
	}
	remote := got["remote"].Entry
	if remote.URL != "https://mcp.example.com/${KODE_MCP_REMOTE_URL}/${KODE_MCP_REMOTE_URL_2}/mcp?key=${KODE_MCP_REMOTE_URL_3}&page=2" ||
		remote.Headers["Authorization"].Value() != "Bearer ${KODE_MCP_REMOTE_AUTHORIZATION}" || remote.Headers["Accept"].Value() != "application/json" {
		t.Errorf("remote: %s, %q, %q", remote.URL, remote.Headers["Authorization"].Value(), remote.Headers["Accept"].Value())
	}
	if ready := got["ready"].Entry; ready.Headers["Authorization"].Value() != "Bearer ${MY_TOKEN}" || ready.URL != "https://${HOST:-mcp.example.com}/mcp" {
		t.Errorf("variables of the user are not as they were: %s", ready.URL)
	}
}

// What kode does not take over of an entry is named, and never with its value.
func TestForeignServersSayWhatTheyLose(t *testing.T) {
	t.Parallel()
	got := readTheirs(t, `{"mcpServers": {
  "all": {"type": "stdio", "command": "x", "args": ["--port", "1"], "env": {"A": "1"}, "timeout": 5000},
  "some": {"command": "x", "envKeys": ["MADE_UP_NAME"], "apiKeyEnv": "MADE_UP_NAME", "alwaysLoad": true, "Headers": {}, "a1b2c3d4e5f6g7h8i9": 1},
  "ours": {"command": "x", "env_keys": ["MADE_UP_NAME"]},
  "web": {"type": "http", "url": "https://example.com/mcp", "api_key_env": "MADE_UP_NAME"},
  "signs-in": {"type": "http", "url": "https://example.com/mcp", "oauth": {"clientId": "c", "callbackPort": 1234}}
}}`)
	for name, want := range map[string][]string{
		"all": nil, "some": {"(hidden)", "alwaysLoad", "apiKeyEnv", "envKeys"}, "ours": {"env_keys"}, "web": {"api_key_env"}, "signs-in": nil,
	} {
		if s := got[name]; s.Why != "" || !slices.Equal(s.Without, want) {
			t.Errorf("%s is left out because %q and loses %q, want %q", name, s.Why, s.Without, want)
		}
	}
}

func TestBrokenForeignFilesSayNoMoreThanWhere(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "theirs.json")
	for text, want := range map[string]string{
		`{"mcpServers": {"a": {"env": {"KEY": "made-up-one" "x"}}}}`: "not valid JSON",
		`{"mcpServers": ["made-up-one"]}`:                            "a group {...} belongs here",
		`{"mcpServers": {"a": `:                                      "ends too early",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadForeignServers(path, nil, "", neverAKey); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "made-up") {
			t.Errorf("%s: %v", text, err)
		}
	}
	if s, err := ReadForeignServers(filepath.Join(dir, "none"), nil, "", neverAKey); err != nil || s != nil {
		t.Errorf("a missing file: %v, %v", s, err)
	}
	if _, err := ReadForeignServers(dir, nil, "", neverAKey); err == nil {
		t.Error("a directory was read")
	}
}

func TestSaveForeignServers(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config, env := filepath.Join(home, "config.yaml"), filepath.Join(home, ".env")
	const before = "# mine\nproviders:\n  p:\n    base_url: https://api.example.com/v1\n\nmcp:\n  servers:\n    Github: # the one I have\n      command: mine\n"
	for path, text := range map[string]string{config: before, env: "KODE_API_KEY=first\nKODE_MCP_REMOTE_AUTHORIZATION=\"of another\"\n"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := readTheirs(t, theirs)
	all := []ForeignServer{got["github"], got["odd-name"], got["remote"], got["old"]}
	// Two that run at once do no harm.
	var wg sync.WaitGroup
	added := make([][]string, 2)
	for i := range added {
		wg.Go(func() {
			var err error
			if added[i], err = SaveForeignServers(home, all); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if total := slices.Sorted(slices.Values(slices.Concat(added...))); !slices.Equal(total, []string{"odd-name", "remote"}) {
		t.Errorf("added %q", added)
	}
	raw, err := os.ReadFile(config)
	if err != nil || !strings.HasPrefix(string(raw), "# mine\n") || !strings.Contains(string(raw), "# the one I have") || strings.Contains(string(raw), "made-up") {
		t.Errorf("config.yaml, %v:\n%s", err, raw)
	}
	keys, err := dotEnvNames(env)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"KODE_API_KEY": "first", "KODE_MCP_REMOTE_AUTHORIZATION": "of another", "KODE_MCP_REMOTE_AUTHORIZATION_2": "made-up-seven",
		"KODE_MCP_ODD_NAME_API_KEY": "made-up-two", "KODE_MCP_ODD_NAME_TOKEN": "made-up-three", "KODE_MCP_ODD_NAME_X_API_KEY": "made-up-four",
		"KODE_MCP_ODD_NAME_NOTE": "made up 5!", "KODE_MCP_REMOTE_URL": "s", "KODE_MCP_REMOTE_URL_2": "a1b2c3d4e5f6a7b8c9d0", "KODE_MCP_REMOTE_URL_3": "madeupsix",
		"KODE_MCP_ODD_NAME_REGION": "eu-west",
	}
	if !maps.Equal(keys, want) {
		t.Errorf(".env has %v\nwant %v", keys, want)
	}
	if info, err := os.Stat(env); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf(".env: %v, %v", info, err)
	}
	// What is connected to is what it was there.
	cfg := DefaultConfig()
	if err := overlayYAML(raw, &cfg, config); err != nil {
		t.Fatal(err)
	}
	resolveMCPConfigSecrets(&cfg.MCP, func(name string) (string, bool) { v, ok := keys[name]; return v, ok }, true)
	if remote := cfg.MCP.Servers["remote"].Filled(); remote.URL != "https://mcp.example.com/s/a1b2c3d4e5f6a7b8c9d0/mcp?key=madeupsix&page=2" || remote.Headers["Authorization"].Value() != "Bearer made-up-seven" {
		t.Errorf("remote connects to %s", remote.URL)
	}
	if names := UserMCPServers(home); !slices.Equal(names, []string{"Github", "odd-name", "remote"}) {
		t.Errorf("servers now: %q", names)
	}
	if _, err := SaveForeignServers(t.TempDir(), all); err == nil || !strings.Contains(err.Error(), "/setup") {
		t.Errorf("without a config.yaml: %v", err)
	}
}

// A file that has grown for years is read, and quickly.
func TestALargeForeignFileIsRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "theirs.json")
	text := fmt.Sprintf(`{"mcpServers": {"a": {"command": "x"}}, "projects": {"/p": {"history": [%q]}}}`, strings.Repeat("words ", 50<<20/6))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadForeignServers(path, nil, "", neverAKey); err != nil || len(s) != 1 {
		t.Errorf("%d servers, %v", len(s), err)
	}
}
