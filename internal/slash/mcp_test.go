package slash_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

type fakeMCPController struct {
	statuses []mcp.ServerStatus
	calls    []string
}

func (f *fakeMCPController) Status() []mcp.ServerStatus { return f.statuses }
func (f *fakeMCPController) Notices() []string {
	return []string{"project .mcp.json ignored: \x1b]52;c;x\x07"}
}

func (f *fakeMCPController) ServerTools(_ context.Context, name string) ([]mcp.ToolInfo, mcp.ServerStatus, error) {
	f.calls = append(f.calls, "tools "+name)
	return f.statuses[0].Tools, f.statuses[0], nil
}

func (f *fakeMCPController) Reconnect(_ context.Context, name string) (string, error) {
	f.calls = append(f.calls, "reconnect "+name)
	return "reconnected", nil
}

func (f *fakeMCPController) SetEnabled(_ context.Context, name string, enabled bool) (string, error) {
	if enabled {
		f.calls = append(f.calls, "enable "+name)
	} else {
		f.calls = append(f.calls, "disable "+name)
	}
	return "toggled", nil
}

func (f *fakeMCPController) TrustServer(_ context.Context, name string) (string, error) {
	f.calls = append(f.calls, "trust "+name)
	return "trusted", nil
}

func (f *fakeMCPController) UntrustServer(name string) (string, error) {
	f.calls = append(f.calls, "untrust "+name)
	return "untrusted", nil
}

func (f *fakeMCPController) Prompts() []mcp.PromptInfo { return f.statuses[0].Prompts }

func (f *fakeMCPController) Prompt(_ context.Context, command, args string) (string, error) {
	f.calls = append(f.calls, "prompt "+command+" "+args)
	if args == "" {
		return "", errors.New("usage: /" + command + " <file>")
	}
	return "the text", nil
}

func TestMCPPromptsAreCommands(t *testing.T) {
	t.Parallel()
	ctrl := &fakeMCPController{statuses: []mcp.ServerStatus{{Name: "gh", Enabled: true, Trust: mcp.TrustTrusted, Prompts: []mcp.PromptInfo{
		{Server: "gh", RawName: "Review", Command: "mcp__gh__review", Description: "Review a file \x1b[31m", Args: []mcp.PromptArg{{Name: "file", Required: true}}, Project: true},
		{Server: "gh", RawName: "plain", Command: "mcp__gh__plain"},
	}}}}
	r := slash.NewRouter(slash.Options{MCP: ctrl})
	specs := make(map[string]slash.CommandSpec)
	for _, c := range r.Commands() {
		specs[c.Name] = c
	}
	if got := specs["mcp__gh__review"]; got.ArgHint != "<file>" || !got.Project || got.Description == "" {
		t.Errorf("spec = %+v", got)
	}
	if got := specs["mcp__gh__plain"]; got.Description != "prompt of the MCP server gh" || got.Project {
		t.Errorf("spec without a description = %+v", got)
	}
	res, err := r.Dispatch(t.Context(), "/mcp__gh__Review main.go now")
	if err != nil || !res.Handled || res.AgentPrompt != "the text" || res.Output == "" {
		t.Errorf("dispatch = %+v, %v", res, err)
	}
	if res, err := r.Dispatch(t.Context(), "/mcp__gh__review"); err == nil || res.AgentPrompt != "" || !res.Handled {
		t.Errorf("without its argument = %+v, %v", res, err)
	}
	if want := []string{"prompt mcp__gh__review main.go now", "prompt mcp__gh__review "}; !slices.Equal(ctrl.calls, want) {
		t.Errorf("calls = %q, want %q", ctrl.calls, want)
	}
	for _, line := range []string{"/mcp", "/mcp tools gh"} {
		if res, err := r.Dispatch(t.Context(), line); err != nil || !strings.Contains(res.Output, "/mcp__gh__review") || strings.Contains(res.Output, "\x1b") {
			t.Errorf("%s = %q, %v", line, res.Output, err)
		}
	}
	if res, err := slash.NewRouter(slash.Options{}).Dispatch(t.Context(), "/mcp__gh__review x"); err != nil || !strings.Contains(res.Output, "unknown command") {
		t.Errorf("without MCP = %+v, %v", res, err)
	}
}

func TestMCPCommandListsServersAndDispatchesActions(t *testing.T) {
	t.Parallel()
	ctrl := &fakeMCPController{statuses: []mcp.ServerStatus{{
		Name:      "gh",
		Source:    mcp.SourceGlobal,
		Transport: "stdio",
		Endpoint:  "/usr/local/bin/gh-mcp",
		Enabled:   true,
		Trust:     mcp.TrustTrusted,
		State:     mcp.ConnConnected,
		Error:     "last error \x1b[2J",
		Tools: []mcp.ToolInfo{{
			RawName:     "create_issue",
			ExposedName: "mcp__gh__create_issue",
			Description: "Create an issue \u202e",
		}},
	}}}
	sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, false), Session: &fakeSession{}, MCP: ctrl})
	ctx := context.Background()

	res, err := sr.Dispatch(ctx, "/mcp")
	if err != nil || !res.Handled {
		t.Fatalf("/mcp = (%+v, %v)", res, err)
	}
	for _, want := range []string{"gh", "connected", "trusted", "mcp__gh__create_issue", "/usr/local/bin/gh-mcp"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/mcp output missing %q:\n%s", want, res.Output)
		}
	}
	if strings.ContainsAny(res.Output, "\x1b\x07") {
		t.Errorf("/mcp output carries raw control characters: %q", res.Output)
	}

	res, err = sr.Dispatch(ctx, "/mcp tools gh")
	if err != nil || !strings.Contains(res.Output, "Create an issue") || strings.ContainsRune(res.Output, '\u202e') {
		t.Fatalf("/mcp tools gh = (%q, %v)", res.Output, err)
	}

	for _, line := range []string{"/mcp reconnect gh", "/mcp reconnect", "/mcp disable gh", "/mcp enable gh", "/mcp trust gh", "/mcp untrust gh"} {
		if _, err := sr.Dispatch(ctx, line); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	want := []string{"tools gh", "reconnect gh", "reconnect ", "disable gh", "enable gh", "trust gh", "untrust gh"}
	if strings.Join(ctrl.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", ctrl.calls, want)
	}

	if _, err := sr.Dispatch(ctx, "/mcp enable"); err == nil {
		t.Error("/mcp enable without a server was accepted")
	}
	if _, err := sr.Dispatch(ctx, "/mcp frobnicate"); err == nil {
		t.Error("unknown /mcp subcommand was accepted")
	}
}

func TestMCPCommandWithoutServers(t *testing.T) {
	t.Parallel()
	sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, false), Session: &fakeSession{}})
	res, err := sr.Dispatch(context.Background(), "/mcp")
	if err != nil || !strings.Contains(res.Output, "none configured") {
		t.Fatalf("/mcp = (%+v, %v)", res, err)
	}
}
