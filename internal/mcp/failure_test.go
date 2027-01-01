package mcp_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// said is a server that prints text and then ends, or with waits stays silent.
type said struct {
	io.Reader
	done  chan struct{}
	waits bool
}

func (s *said) Read(b []byte) (int, error) {
	n, err := s.Reader.Read(b)
	if err == io.EOF && s.waits {
		<-s.done
	}
	return n, err
}
func (s *said) Write(b []byte) (int, error) { return len(b), nil }
func (s *said) Close() error                { close(s.done); return nil }

// Who has written a server into a file reads there what is wrong with it, and where to
// look, in no words of a programming language.
func TestWhyAServerDidNotComeUp(t *testing.T) {
	t.Parallel()
	noProgram := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(noProgram, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	starts := func(text string, waits bool) mcp.StdioStarter {
		return func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
			return &said{strings.NewReader(text), make(chan struct{}), waits}, nil
		}
	}
	const check = "check its command in ~/.kode/config.yaml"
	for name, tc := range map[string]struct {
		command string
		start   mcp.StdioStarter
		want    string
	}{
		"no such program":   {"/no/such/server", nil, "there is no program /no/such/server · " + check},
		"no program":        {noProgram, nil, "notes.txt is not marked as a program · chmod +x makes it one, or " + check},
		"a folder":          {filepath.Dir(noProgram), nil, " is a folder, not a program · " + check},
		"it ends":           {"fake", starts("", false), "its program ended before it answered · " + check},
		"it talks and ends": {"fake", starts("hello-not-json\n", false), "its program ended, and what it printed is no MCP message: hello-not-json · " + check},
		"it is silent":      {"fake", starts("", true), "it did not answer within 50ms · " + check},
		"it talks":          {"fake", starts("hello there\nand more\n", true), "it did not answer within 50ms; it printed other text than MCP messages: hello there · " + check},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			timeout := 50 * time.Millisecond
			if !strings.Contains(tc.want, "within "+timeout.String()) {
				timeout = 10 * time.Second // on a busy machine it would be over first
			}
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: tc.command, Timeout: config.Duration(timeout)}}
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: tc.start})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			if notices := strings.Join(mgr.Notices(), "\n"); !strings.Contains(notices, `"srv" is not connected: `) || !strings.HasSuffix(notices, tc.want) {
				t.Errorf("notices = %q, want %q", notices, tc.want)
			}
		})
	}
}

// Who forgot to set a variable, or wrote a whole command line as the command, reads that.
func TestMistakesInTheEntryOfAServer(t *testing.T) {
	t.Setenv("MCPTEST_SET", "x")
	for name, tc := range map[string]struct {
		server config.MCPServerConfig
		want   string
	}{
		"env_keys without a value": {config.MCPServerConfig{Command: "/usr/bin/fake", EnvKeys: []string{"MCPTEST_SET", "MCPTEST_UNSET"}},
			`"srv" starts without MCPTEST_UNSET, which ~/.kode/config.yaml names for it and which has no value`},
		"api_key_env without a value": {config.MCPServerConfig{URL: "http://127.0.0.1:1/mcp", APIKeyEnv: "MCPTEST_UNSET"},
			`"srv" starts without MCPTEST_UNSET, which`},
		"a command line":             {config.MCPServerConfig{Command: "no-such-npx -y server"}, "command is the program alone, and what follows it goes into args"},
		"a command line with a path": {config.MCPServerConfig{Command: "python3 tools/server.py"}, "command is the program alone, and what follows it goes into args"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newRedTeamEnv(t, "default")
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": tc.server}
			mgr, err := mcp.NewManager(mcp.ManagerOptions{Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, LookPath: exec.LookPath,
				StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
					return &said{strings.NewReader(""), make(chan struct{}), false}, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			if notices := strings.Join(mgr.Notices(), "\n"); !strings.Contains(notices, tc.want) || strings.Contains(notices, "MCPTEST_SET") {
				t.Errorf("notices = %q, want %q", notices, tc.want)
			}
		})
	}
}
