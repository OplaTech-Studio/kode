package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// MCPController inspects, trusts, toggles, and reconnects MCP servers for /mcp.
type MCPController interface {
	Status() []mcp.ServerStatus
	ServerTools(ctx context.Context, name string) ([]mcp.ToolInfo, mcp.ServerStatus, error)
	Reconnect(ctx context.Context, name string) (string, error)
	SetEnabled(ctx context.Context, name string, enabled bool) (string, error)
	TrustServer(ctx context.Context, name string) (string, error)
	AllowNetwork(ctx context.Context, name string) (string, error)
	UntrustServer(name string) (string, error)
	Login(ctx context.Context, name string) (string, error)
	Logout(name string) (string, error)
	Notices() []string
	Prompts() []mcp.PromptInfo
	Prompt(ctx context.Context, command, args string) (string, error)
}

// mcpPromptPrefix begins the command of every prompt of an MCP server.
const mcpPromptPrefix = "mcp__"

func (r *Router) mcpPromptSpecs() []CommandSpec {
	if r.opts.MCP == nil {
		return nil
	}
	var specs []CommandSpec
	for _, p := range r.opts.MCP.Prompts() {
		desc := p.Description
		if desc == "" {
			desc = "prompt of the MCP server " + p.Server
		}
		specs = append(specs, CommandSpec{Name: p.Command, ArgHint: p.Usage(), Description: desc, Project: p.Project})
	}
	return specs
}

func (r *Router) runMCPPrompt(ctx context.Context, name, args string) (Result, error) {
	text, err := r.opts.MCP.Prompt(ctx, name, args)
	if err != nil {
		return Result{Handled: true}, err
	}
	return Result{Handled: true, Output: "prompt loaded from its MCP server", AgentPrompt: text}, nil
}

const mcpUsage = "usage: /mcp [tools <server> | reconnect [server] | enable <server> | disable <server> | trust <server> | untrust <server> | network <server> | login <server> | logout <server>]"

func (r *Router) handleMCP(ctx context.Context, args string) (string, error) {
	if r.opts.MCP == nil {
		return "no MCP servers yet", nil
	}

	fields := strings.Fields(strings.TrimSpace(args))
	if len(fields) == 0 {
		if r.canPick() && len(r.opts.MCP.Status()) > 0 {
			return r.pickMCP(ctx)
		}
		return r.mcpStatusText(), nil
	}

	sub := strings.ToLower(fields[0])
	rest := fields[1:]
	if run := r.mcpServerCommand(ctx, sub); run != nil {
		if len(rest) != 1 {
			return "", fmt.Errorf("usage: /mcp %s <server>", sub)
		}
		return run(rest[0])
	}
	switch sub {
	case "list", "status":
		if len(rest) != 0 {
			return "", errors.New(mcpUsage)
		}
		return r.mcpStatusText(), nil
	case "reconnect", "restart":
		if len(rest) > 1 {
			return "", errors.New("usage: /mcp reconnect [server]")
		}
		return r.opts.MCP.Reconnect(ctx, strings.Join(rest, ""))
	default:
		if len(fields) == 1 {
			for _, st := range r.opts.MCP.Status() {
				if st.Name == fields[0] {
					return r.mcpServerToolsText(ctx, fields[0])
				}
			}
		}
		return "", errors.New(mcpUsage)
	}
}

// mcpServerCommand returns what the subcommand sub does to one named server, or
// nil when it is not such a one.
func (r *Router) mcpServerCommand(ctx context.Context, sub string) func(server string) (string, error) {
	c := r.opts.MCP
	switch sub {
	case "tools":
		return func(server string) (string, error) { return r.mcpServerToolsText(ctx, server) }
	case "enable", "disable":
		return func(server string) (string, error) { return c.SetEnabled(ctx, server, sub == "enable") }
	case "trust":
		return func(server string) (string, error) { return c.TrustServer(ctx, server) }
	case "network":
		return func(server string) (string, error) { return c.AllowNetwork(ctx, server) }
	case "untrust", "revoke":
		return c.UntrustServer
	case "login", "auth":
		return func(server string) (string, error) { return c.Login(ctx, server) }
	case "logout":
		return c.Logout
	}
	return nil
}

func (r *Router) mcpStatusText() string {
	statuses := r.opts.MCP.Status()
	notices := r.opts.MCP.Notices()
	if len(statuses) == 0 && len(notices) == 0 {
		return "no MCP servers yet; they are set up in\n  every project  ~/.kode/config.yaml, under mcp.servers\n  this project   .mcp.json, or .kode.yaml under mcp.servers"
	}

	var b strings.Builder
	if len(statuses) == 0 {
		b.WriteString("MCP servers: none active")
	} else {
		b.WriteString("MCP servers:")
		for _, st := range statuses {
			enabledWord := "enabled"
			if !st.Enabled {
				enabledWord = "disabled"
			}
			_, _ = fmt.Fprintf(&b, "\n  %-18s  [%s · %s · %s · %s]  %s %s",
				ui.TermSafe(st.Name),
				ui.TermSafe(string(st.Source)),
				enabledWord,
				ui.TermSafe(string(st.Trust)),
				ui.TermSafe(string(st.State)),
				ui.TermSafe(st.Transport),
				ui.TermSafe(st.Endpoint),
			)
			if st.AuthSummary != "" {
				_, _ = fmt.Fprintf(&b, "  (%s)", ui.TermSafe(st.AuthSummary))
			}
			if len(st.Tools) > 0 {
				names := make([]string, len(st.Tools))
				for i, tl := range st.Tools {
					names[i] = ui.TermSafe(tl.ExposedName)
				}
				_, _ = fmt.Fprintf(&b, "\n    tools (%d): %s", len(st.Tools), strings.Join(names, ", "))
			} else {
				b.WriteString("\n    tools: 0")
			}
			if len(st.Prompts) > 0 {
				_, _ = fmt.Fprintf(&b, "\n    prompts (%d): %s", len(st.Prompts), strings.Join(promptCommands(st.Prompts), ", "))
			}
			if st.Error != "" {
				_, _ = fmt.Fprintf(&b, "\n    error: %s", ui.TermSafe(st.Error))
			}
		}
	}
	for _, n := range notices {
		b.WriteString("\n  [warn] " + ui.TermSafe(n))
	}
	b.WriteString("\n(/mcp tools <server> · /mcp reconnect [server] · /mcp enable|disable <server> · /mcp trust|untrust <server> · /mcp login|logout <server>)")
	return b.String()
}

func promptCommands(prompts []mcp.PromptInfo) []string {
	names := make([]string, len(prompts))
	for i, p := range prompts {
		names[i] = "/" + ui.TermSafe(p.Command)
	}
	return names
}

func (r *Router) mcpServerToolsText(ctx context.Context, serverName string) (string, error) {
	toolList, st, err := r.opts.MCP.ServerTools(ctx, serverName)
	if err != nil {
		return "", err
	}
	enabledWord := "enabled"
	if !st.Enabled {
		enabledWord = "disabled"
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "MCP server %s (%s · %s · %s · %s):",
		ui.TermSafe(st.Name),
		ui.TermSafe(string(st.Source)),
		enabledWord,
		ui.TermSafe(string(st.Trust)),
		ui.TermSafe(string(st.State)),
	)
	_, _ = fmt.Fprintf(&b, "\n  endpoint: %s %s", ui.TermSafe(st.Transport), ui.TermSafe(st.Endpoint))
	if st.AuthSummary != "" {
		_, _ = fmt.Fprintf(&b, "\n  auth:     %s", ui.TermSafe(st.AuthSummary))
	}
	if st.Error != "" {
		_, _ = fmt.Fprintf(&b, "\n  error:    %s", ui.TermSafe(st.Error))
	}
	if len(toolList) == 0 {
		b.WriteString("\n  tools:    none")
	} else {
		_, _ = fmt.Fprintf(&b, "\n  tools (%d):", len(toolList))
	}
	for _, tl := range toolList {
		_, _ = fmt.Fprintf(&b, "\n    %-28s  %s", ui.TermSafe(tl.ExposedName), ui.TermSafe(tl.Description))
	}
	if len(st.LeftOut) > 0 {
		_, _ = fmt.Fprintf(&b, "\n  left out (%d), as they cannot be used:", len(st.LeftOut))
	}
	for _, why := range st.LeftOut {
		b.WriteString("\n    " + ui.TermSafe(why))
	}
	if len(st.Prompts) > 0 {
		_, _ = fmt.Fprintf(&b, "\n  prompts (%d):", len(st.Prompts))
	}
	for _, p := range st.Prompts {
		_, _ = fmt.Fprintf(&b, "\n    %-28s  %s", ui.TermSafe(strings.TrimSpace("/"+p.Command+" "+p.Usage())), ui.TermSafe(p.Description))
	}
	return b.String(), nil
}

func (r *Router) pickMCP(ctx context.Context) (string, error) {
	statuses := r.opts.MCP.Status()
	if len(statuses) == 0 {
		return r.mcpStatusText(), nil
	}

	items := make([]ui.PickItem, 0, len(statuses)+1)
	canReconnectAny := false
	for _, st := range statuses {
		if st.Enabled && st.Trust == mcp.TrustTrusted {
			canReconnectAny = true
		}
		var keys []ui.PickKey
		if st.Enabled && st.Trust == mcp.TrustTrusted {
			keys = append(keys, ui.PickKey{Key: 'r', Label: "reconnect"})
		}
		if st.Trust != mcp.TrustTrusted {
			keys = append(keys, ui.PickKey{Key: 't', Label: "trust"})
		}
		if st.Enabled {
			keys = append(keys, ui.PickKey{Key: 'd', Label: "disable"})
		} else {
			keys = append(keys, ui.PickKey{Key: 'e', Label: "enable"})
		}
		items = append(items, ui.PickItem{
			Label: ui.TermSafe(st.Name),
			Note:  ui.TermSafe(mcpNote(st)),
			Keys:  slices.Clip(keys),
		})
	}
	if canReconnectAny {
		items = append(items, ui.PickItem{
			Label: "Reconnect all enabled servers",
			Note:  "asks each for its tools again",
		})
	}

	idx, key, ok, err := r.pickKey(ctx, "MCP servers", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if canReconnectAny && idx == len(statuses) {
		return r.opts.MCP.Reconnect(ctx, "")
	}

	chosen := statuses[idx]
	switch key {
	case 'r':
		return r.opts.MCP.Reconnect(ctx, chosen.Name)
	case 't':
		return r.opts.MCP.TrustServer(ctx, chosen.Name)
	case 'd':
		return r.opts.MCP.SetEnabled(ctx, chosen.Name, false)
	case 'e':
		return r.opts.MCP.SetEnabled(ctx, chosen.Name, true)
	}
	return r.pickMCPServerAction(ctx, chosen)
}

// mcpNote says how a server is, for its row in the list, and why it is not connected.
func mcpNote(st mcp.ServerStatus) string {
	state := string(st.State)
	switch {
	case !st.Enabled:
		state = "disabled"
	case st.Trust == mcp.TrustUntrusted:
		state = "not trusted yet"
	case st.Trust != mcp.TrustTrusted:
		state = "changed since you trusted it"
	case st.State == mcp.ConnConnected:
		state = fmt.Sprintf("connected · %d %s", len(st.Tools), textutil.Plural(len(st.Tools), "tool", "tools"))
	case st.State == mcp.ConnError && st.Error != "":
		state = "not connected: " + st.Error
	case st.State == mcp.ConnError || st.State == mcp.ConnDisconnected:
		state = "not connected"
	}
	return state + " · " + st.Endpoint + " · " + string(st.Source)
}

func (r *Router) pickMCPServerAction(ctx context.Context, st mcp.ServerStatus) (string, error) {
	type actionKind uint8
	const (
		actTools actionKind = iota
		actReconnect
		actEnable
		actDisable
		actTrust
		actNetwork
		actUntrust
		actLogin
		actLogout
	)
	type actionItem struct {
		kind  actionKind
		label string
		note  string
	}
	var actions []actionItem
	actions = append(actions, actionItem{
		kind:  actTools,
		label: "Show tools and status",
		note:  fmt.Sprintf("%d %s", len(st.Tools), textutil.Plural(len(st.Tools), "tool", "tools")),
	})
	if st.Trust != mcp.TrustTrusted {
		label := "Trust server"
		if st.Trust == mcp.TrustToolsModified {
			label = "Review and re-trust the modified tools and prompts"
		}
		actions = append(actions, actionItem{kind: actTrust, label: label, note: ui.TermSafe(string(st.Trust))})
	}
	if st.Enabled && st.Trust == mcp.TrustTrusted {
		actions = append(actions, actionItem{kind: actReconnect, label: "Reconnect", note: "starts it again and checks that its tools are the same"})
	}
	if st.Enabled {
		actions = append(actions, actionItem{kind: actDisable, label: "Disable", note: "disconnects immediately"})
	} else {
		actions = append(actions, actionItem{kind: actEnable, label: "Enable", note: "connects if trusted"})
	}
	if st.Offline {
		actions = append(actions, actionItem{kind: actNetwork, label: "Allow network access", note: "its sandbox has none"})
	}
	if st.Trust == mcp.TrustTrusted {
		actions = append(actions, actionItem{kind: actUntrust, label: "Revoke trust", note: "disconnects and blocks calls"})
	}

	switch {
	case !st.TakesSignIn || !st.Enabled || st.Trust != mcp.TrustTrusted:
	case st.AuthSummary != "":
		actions = append(actions, actionItem{kind: actLogin, label: "Sign in again", note: "with another account or for more access"},
			actionItem{kind: actLogout, label: "Sign out", note: "deletes the tokens and disconnects"})
	default:
		actions = append(actions, actionItem{kind: actLogin, label: "Sign in", note: "opens the server's sign-in page in your browser"})
	}

	pickItems := make([]ui.PickItem, len(actions))
	for i, a := range actions {
		pickItems[i] = ui.PickItem{Label: a.label, Note: a.note}
	}
	ai, ok, err := r.pick(ctx, "MCP server "+ui.TermSafe(st.Name), pickItems)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch actions[ai].kind {
	case actTools:
		return r.mcpServerToolsText(ctx, st.Name)
	case actReconnect:
		return r.opts.MCP.Reconnect(ctx, st.Name)
	case actEnable:
		return r.opts.MCP.SetEnabled(ctx, st.Name, true)
	case actDisable:
		return r.opts.MCP.SetEnabled(ctx, st.Name, false)
	case actTrust:
		return r.opts.MCP.TrustServer(ctx, st.Name)
	case actNetwork:
		return r.opts.MCP.AllowNetwork(ctx, st.Name)
	case actUntrust:
		return r.opts.MCP.UntrustServer(st.Name)
	case actLogin:
		return r.opts.MCP.Login(ctx, st.Name)
	case actLogout:
		return r.opts.MCP.Logout(st.Name)
	default:
		return r.mcpServerToolsText(ctx, st.Name)
	}
}
