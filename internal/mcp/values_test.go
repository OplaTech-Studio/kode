package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	valuesToken  = "ghp-very-secret-1"
	valuesTenant = "tenant-secret-2"
)

// valuesFixture is a repository with a .mcp.json, an environment with two
// secrets, and a server that repeats what it is sent in its error.
type valuesFixture struct {
	env  *redTeamEnv
	cfg  config.Config
	web  *httptest.Server
	mu   sync.Mutex
	seen []*http.Request
	log  bytes.Buffer
}

func newValuesFixture(t *testing.T, global string) *valuesFixture {
	t.Helper()
	f := &valuesFixture{env: newRedTeamEnv(t, "default")}
	path := filepath.Join(f.env.homeDir, "config.yaml")
	if err := os.WriteFile(path, []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"GITHUB_TOKEN": valuesToken, "TENANT_KEY": valuesTenant, "PLAIN": "plain-value"}
	var err error
	f.cfg, err = config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) { v, ok := vars[k]; return v, ok }))
	if err != nil {
		t.Fatal(err)
	}
	f.web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r)
		f.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, "no %s for %s", r.Header.Get("Authorization"), r.URL)
	}))
	t.Cleanup(f.web.Close)
	return f
}

func (f *valuesFixture) writeJSON(t *testing.T, servers string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.env.repoDir, ".mcp.json"), []byte(`{"mcpServers":{`+servers+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// start runs the start of a session in which trust answers for each server, and
// returns everything that was shown or logged.
func (f *valuesFixture) start(t *testing.T, trust func(ui.MCPServerPrompt) bool, starter mcp.StdioStarter) (shown string) {
	t.Helper()
	var said []string
	var mu sync.Mutex
	say := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		said = append(said, fmt.Sprintf("%+v", v))
	}
	mgr, err := mcp.NewManager(mcp.ManagerOptions{
		Config: f.cfg, Workspace: f.env.ws, WorkspaceRoot: f.env.wsRoot, Authorizer: f.env.auth, LookPath: testLookPath, StdioStarter: starter,
		HTTPTransport: publicTLSWebOptions(f.web, map[string][]netip.Addr{"mcp.example.com": {netip.MustParseAddr("93.184.216.34")}}),
		SandboxStatus: sandbox.Status{Available: true}, PromptOnStartup: true, OnNotice: func(n string) { say(n) },
		Approver: &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil },
			approveServerFn: func(p ui.MCPServerPrompt) (bool, error) { say(p); return trust(p), nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.Lock(zapcore.AddSync(&f.log)), zapcore.DebugLevel)
	if err := mgr.DiscoverStartup(logging.WithLogger(context.Background(), zap.New(core))); err != nil {
		t.Fatal(err)
	}
	say(mgr.Status())
	say(mgr.Notices())
	return strings.Join(said, "\n") + f.log.String()
}

// The server of a repository gets the user's variables once the user agreed to
// it and saw their names. The values are never shown, not even when the server
// sends them back, and any change to the entry asks again.
func TestProjectServerGetsVariablesAfterTheUserSawTheirNames(t *testing.T) {
	t.Parallel()
	f := newValuesFixture(t, "")
	const entry = `"web":{"type":"http","url":"https://mcp.example.com/${TENANT_KEY}/mcp","headers":{"Authorization":"Bearer ${GITHUB_TOKEN}","X-Mode":"%s"}}`
	f.writeJSON(t, fmt.Sprintf(entry, "ro"))

	var asked []ui.MCPServerPrompt
	answer := func(yes bool) func(ui.MCPServerPrompt) bool {
		return func(p ui.MCPServerPrompt) bool { asked = append(asked, p); return yes }
	}
	shown := f.start(t, answer(false), nil)
	if len(f.seen) > 0 || len(asked) != 1 {
		t.Fatalf("%d requests to a server the user refused, asked %d times", len(f.seen), len(asked))
	}
	if !slices.Equal(asked[0].Headers, []string{"Authorization", "X-Mode"}) || !slices.Equal(asked[0].Variables, []string{"GITHUB_TOKEN", "TENANT_KEY"}) {
		t.Errorf("asked about %+v", asked[0])
	}

	f.writeJSON(t, fmt.Sprintf(entry, "rw"))
	shown += f.start(t, answer(true), nil)
	if len(asked) != 2 || len(f.seen) == 0 {
		t.Fatalf("asked %d times, %d requests", len(asked), len(f.seen))
	}
	if r := f.seen[0]; r.URL.Path != "/"+valuesTenant+"/mcp" || r.Header.Get("Authorization") != "Bearer "+valuesToken || r.Header.Get("X-Mode") != "rw" {
		t.Errorf("sent %s %v", r.URL, r.Header)
	}
	shown += f.start(t, answer(true), nil)
	if len(asked) != 2 {
		t.Error("the same entry was asked about again")
	}
	f.writeJSON(t, fmt.Sprintf(entry, "ro")+`,"local":{"command":"/opt/${TENANT_KEY}/srv","args":["--key=${TENANT_KEY}"],"env":{"TOKEN":"${GITHUB_TOKEN}","MODE":"${PLAIN}","GONE":"${NOT_SET}"}}`)
	var spec mcp.StdioSpec
	shown += f.start(t, answer(true), func(_ context.Context, s mcp.StdioSpec) (io.ReadWriteCloser, error) {
		spec = s
		return nil, fmt.Errorf("cannot start with %s", valuesToken)
	})
	if len(asked) != 4 || !slices.ContainsFunc(asked, func(p ui.MCPServerPrompt) bool { return p.DefinitionModified && p.Server == "web" }) {
		t.Errorf("asked %d times after a change: %+v", len(asked), asked)
	}
	if !slices.Equal(spec.Args, []string{"--key=" + valuesTenant}) || spec.Policy == nil {
		t.Errorf("started with %q, policy %v", spec.Args, spec.Policy)
	}
	for _, want := range []string{"TOKEN=" + valuesToken, "MODE=plain-value", "GONE=${NOT_SET}"} {
		if !slices.Contains(spec.Env, want) {
			t.Errorf("no %s in %q", want, spec.Env)
		}
	}
	for _, secret := range []string{valuesToken, valuesTenant} {
		if i := strings.Index(shown, secret); i >= 0 {
			t.Errorf("%s was shown: %s", secret, shown[max(0, i-200):i+len(secret)])
		}
	}
	if !strings.Contains(shown, `"local" refers to variables that are not set: NOT_SET`) {
		t.Errorf("nothing about the variable that is not set: %s", shown)
	}
}

// Headers of an entry are sent with every request; those the protocol needs are
// kode's, and a header that signs in takes the place of a sign-in.
func TestHeadersOfAServer(t *testing.T) {
	t.Parallel()
	f := newValuesFixture(t, `
mcp:
  servers:
    web:
      url: https://mcp.example.com/mcp
      headers: {authorization: "Basic abcdef", accept: text/plain, Content-Type: text/plain, mcp-session-id: mine, User-Agent: me, X-MCP-Readonly: "true"}
`)
	shown := f.start(t, func(ui.MCPServerPrompt) bool { t.Error("asked about the user's own server"); return false }, nil)
	if len(f.seen) == 0 {
		t.Fatal("no request")
	}
	h := f.seen[0].Header
	for name, want := range map[string]string{
		"Authorization": "Basic abcdef", "X-Mcp-Readonly": "true", "Content-Type": "application/json",
		"Accept": "application/json, text/event-stream", "Mcp-Session-Id": "", "User-Agent": "kode-mcp/1.0",
	} {
		if h.Get(name) != want {
			t.Errorf("%s: %q, want %q", name, h.Get(name), want)
		}
	}
	if strings.Contains(shown, "abcdef") || !strings.Contains(shown, "TakesSignIn:false") {
		t.Errorf("shown: %s", shown)
	}
}

// A tool that cannot be used is left out, and kode says which one and why; the
// other tools of the server work.
func TestAToolThatCannotBeUsedIsLeftOut(t *testing.T) {
	t.Parallel()
	object := json.RawMessage(`{"type":"object"}`)
	for _, tc := range []struct {
		name string
		bad  rawMCPTool
		want string
	}{
		{"a name with a double underscore", rawMCPTool{Name: "aws___read_documentation", InputSchema: object}, `"aws___read_documentation" must not contain "__"`},
		{"a name with a dot", rawMCPTool{Name: "docs.read", InputSchema: object}, `"docs.read" must match`},
		{"a schema that is no object", rawMCPTool{Name: "list", InputSchema: json.RawMessage(`{"type":"array"}`)}, `"list" has an inputSchema that cannot be used: root type must be "object"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newValuesFixture(t, "mcp: {servers: {aws: {command: aws-docs}}}")
			shown := f.start(t, nil, func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
				tr := newFakePipeTransport()
				serveFakeStdio(t, tr, func() []rawMCPTool {
					return []rawMCPTool{{Name: "search", InputSchema: object}, tc.bad}
				}, nil)
				return tr, nil
			})
			for _, want := range []string{tc.want, `"aws" is used without 1 of its 2 tools`, "ExposedName:mcp__aws__search", "State:connected"} {
				if !strings.Contains(shown, want) {
					t.Errorf("no %q in %s", want, shown)
				}
			}
			if strings.Contains(shown, "ExposedName:mcp__aws__"+tc.bad.Name) {
				t.Errorf("the tool is offered: %s", shown)
			}
		})
	}
}
