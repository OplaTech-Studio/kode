package mcp_test

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A project server has the network only when the user says so, with the trust or
// later, and that is remembered until the trust is revoked.
func TestAProjectServerGetsTheNetworkFromTheUser(t *testing.T) {
	t.Parallel()
	for _, withTrust := range []bool{true, false} {
		env := newRedTeamEnv(t, "default")
		env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp"}}
		approver := &fakeMCPApprover{
			canAnswer: true, giveNetwork: withTrust,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil },
			approveServerFn: func(ui.MCPServerPrompt) (bool, error) { return true, nil },
		}
		var network []bool // of each start
		open := func() *mcp.Manager {
			mgr := newManager(t, env, mcp.ManagerOptions{PromptOnStartup: true, Approver: approver, StdioStarter: needsNetwork(t, &network)})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			return mgr
		}

		mgr := open()
		if st := mgr.Status()[0]; st.Offline == withTrust {
			t.Errorf("with the trust %v: %+v", withTrust, st)
		}
		if !withTrust {
			if !slices.ContainsFunc(mgr.Notices(), func(n string) bool { return strings.Contains(n, "/mcp network repo") }) {
				t.Errorf("notices = %q, want what to do about the network", mgr.Notices())
			}
			if _, err := mgr.AllowNetwork(t.Context(), "repo"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := mgr.AllowNetwork(t.Context(), "nope"); err == nil {
			t.Error("an unknown server was given the network")
		}
		if again := open().Status()[0]; again.State != mcp.ConnConnected || again.Offline {
			t.Errorf("the next session: %+v", again)
		}
		if want := []bool{withTrust, true}; !slices.Equal(network[:2], want) {
			t.Errorf("network of the starts = %v, want %v first", network, want)
		}

		if _, err := mgr.UntrustServer("repo"); err != nil {
			t.Fatal(err)
		}
		approver.giveNetwork = false
		if _, err := mgr.TrustServer(t.Context(), "repo"); err == nil || network[len(network)-1] {
			t.Errorf("trusted anew without the network: %v, starts %v", err, network)
		}
	}
}

// What cannot be saved is not given: neither with the trust nor later, and a yes to the server
// alone after that does not bring it.
func TestANetworkThatCannotBeSavedIsNotGiven(t *testing.T) {
	t.Parallel()
	for _, later := range []bool{false, true} {
		env := newRedTeamEnv(t, "default")
		env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp"}}
		trust := later // the answer to the next prompt
		approver := &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil },
			approveServerFn: func(ui.MCPServerPrompt) (bool, error) { return trust, nil },
		}
		var network []bool // of each start
		mgr := newManager(t, env, mcp.ManagerOptions{PromptOnStartup: true, Approver: approver, StdioStarter: needsNetwork(t, &network)})
		if err := mgr.DiscoverStartup(t.Context()); err != nil {
			t.Fatal(err)
		}
		path := config.MCPTrustPath(env.ws)
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("servers: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		trust, approver.giveNetwork = true, true
		give := mgr.TrustServer
		if later {
			give = mgr.AllowNetwork
		}
		if out, err := give(t.Context(), "repo"); err == nil {
			t.Errorf("later %v: %q although it cannot be saved", later, out)
		}
		if err := os.WriteFile(path, saved, 0o600); err != nil {
			t.Fatal(err)
		}
		approver.giveNetwork = false
		again := mgr.TrustServer
		if later {
			again = mgr.Reconnect
		}
		_, _ = again(t.Context(), "repo") // the server gives up without the network
		if len(network) == 0 || slices.Contains(network, true) {
			t.Errorf("later %v: network of the starts = %v, want none", later, network)
		}
	}
}

// needsNetwork starts a server that gives up when its sandbox has no network, and
// notes for each start whether it had.
func needsNetwork(t *testing.T, starts *[]bool) mcp.StdioStarter {
	start := lookupStarter(t)
	return func(ctx context.Context, spec mcp.StdioSpec) (io.ReadWriteCloser, error) {
		*starts = append(*starts, spec.Policy.AllowNetwork)
		transport, err := start(ctx, spec)
		if err == nil && !spec.Policy.AllowNetwork {
			err = transport.Close()
		}
		return transport, err
	}
}

// The user can stop the wait for a server that does not answer.
func TestTheWaitForServersCanBeStopped(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "slow")
	var asked []string
	mgr := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: func(ctx context.Context, _ mcp.StdioSpec) (io.ReadWriteCloser, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		OnConnecting: func(ctx context.Context, servers []string) (context.Context, func()) {
			asked = servers
			wait, cancel := context.WithCancel(ctx)
			cancel()
			return wait, func() { asked = append(asked, "done") }
		},
	})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"slow", "done"}) {
		t.Errorf("asked %q", asked)
	}
	if st := mgr.Status()[0]; !strings.Contains(st.Error, "/mcp reconnect slow") {
		t.Errorf("status %+v", st)
	}
}
