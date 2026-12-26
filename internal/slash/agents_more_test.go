package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// agentDoc renders a valid sub-agent definition with extra frontmatter lines.
func agentDoc(name, extra string) string {
	return "---\nname: " + name + "\ndescription: Helps with " + name + "\n" + extra + "---\nBody of " + name + ".\n"
}

// writeAgentFile puts content at path, creating the agents directory.
func writeAgentFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// agentHome returns the two directories a sub-agent may live in.
func agentHome(ws config.WorkspacePaths) (userDir, projectDir string) {
	return filepath.Join(ws.HomeDir, "agents"), filepath.Join(ws.WorktreeRoot, ".kode", "agents")
}

// pickLabels lists what a picker showed, row by row with its note.
func pickLabels(items []ui.PickItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Label+" | "+item.Note)
	}
	return out
}

// dispatchAgents runs one /agents line and returns output and error.
func dispatchAgents(t *testing.T, router *slash.Router, line string) (string, error) {
	t.Helper()
	res, err := router.Dispatch(context.Background(), line)
	return res.Output, err
}

// wantAgentsOutput runs line and fails unless the output holds every want.
func wantAgentsOutput(t *testing.T, router *slash.Router, line string, want ...string) string {
	t.Helper()
	out, err := dispatchAgents(t, router, line)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("%s output missing %q:\n%s", line, w, out)
		}
	}
	return out
}

// wantAgentsError runs line and fails unless it fails, with every want in the
// message.
func wantAgentsError(t *testing.T, router *slash.Router, line string, want ...string) {
	t.Helper()
	out, err := dispatchAgents(t, router, line)
	if err == nil {
		t.Fatalf("%s succeeded, want a refusal or failure:\n%s", line, out)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%s error = %v, want containing %q", line, err, w)
		}
	}
}

func TestSlashAgentsUsageRefusals(t *testing.T) {
	t.Parallel()

	_, _, router := newAgentsSlashFixture(t, nil, nil, nil)
	cases := []struct {
		line string
		want string
	}{
		{"/agents list extra", "usage: /agents list"},
		{"/agents show", "usage: /agents show <name> [--project]"},
		{"/agents show --project", "usage: /agents show <name> [--project]"},
		{"/agents show reviewer extra", "usage: /agents show <name> [--project]"},
		{"/agents show -x", "usage: /agents show <name> [--project]"},
		{"/agents show ../bad", "invalid agent name"},
		{"/agents create", "usage: /agents create <name> [--project]"},
		{"/agents create a b", "usage: /agents create <name> [--project]"},
		{"/agents edit", "usage: /agents edit <name> [--project]"},
		{"/agents edit -v reviewer", "usage: /agents edit <name> [--project]"},
		{"/agents trust now", "usage: /agents trust"},
		{"/agents untrust now", "usage: /agents untrust"},
		{"/agents revoke now", "usage: /agents untrust"},
		{"/agents nosuch", "usage: /agents [list | show <name>"},
		{"/agents nosuch extra", "usage: /agents [list"},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			wantAgentsError(t, router, tc.line, tc.want)
		})
	}
}

func TestSlashAgentsListAndShorthand(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
	userDir, _ := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "reviewer.md"), agentDoc("reviewer", "model: fast\nmax_steps: 7\n"))

	wantAgentsOutput(t, router, "/agents list",
		"custom sub-agents:", "reviewer", "user · trusted", "model=fast", "mode=read-write", "tools=all",
		"/agents show <name>")

	// A name that is not a sub-command previews that agent when the catalog
	// knows it, through the alias too.
	for _, line := range []string{"/agents reviewer", "/agent reviewer"} {
		out := wantAgentsOutput(t, router, line,
			"agent reviewer:", "source:      user", "model:       fast", "max_steps:   7", "Body of reviewer.")
		if strings.Contains(out, "UNTRUSTED") || strings.Contains(out, "SHADOWED") {
			t.Errorf("%s marked a trusted user agent:\n%s", line, out)
		}
	}
}

func TestSlashAgentsWithoutCatalog(t *testing.T) {
	t.Parallel()

	_, _, router := newAgentsSlashFixture(t, nil, nil, nil, func(o *slash.Options) { o.Agents = nil })

	wantAgentsOutput(t, router, "/agents",
		"custom sub-agents: none discovered",
		"user dir:    ~/.kode/agents",
		"project dir: .kode/agents",
		"/agents trust")
	wantAgentsOutput(t, router, "/agents list", "custom sub-agents: none discovered")

	wantAgentsError(t, router, "/agents show reviewer", `no custom sub-agent named "reviewer"`)
	wantAgentsError(t, router, "/agents trust", "custom sub-agents catalog is not initialized")
	// Without a catalog no name can be a shorthand, so the usage is all that is left.
	wantAgentsError(t, router, "/agents reviewer", "usage: /agents [list")
}

func TestSlashAgentsWithoutKodeHome(t *testing.T) {
	t.Parallel()

	_, _, router := newAgentsSlashFixture(t, nil, nil, nil, func(o *slash.Options) {
		o.Agents = nil
		o.Workspace.HomeDir = ""
	})

	wantAgentsOutput(t, router, "/agents list", "custom sub-agents: none discovered", "user dir:    ~/.kode/agents")
	wantAgentsError(t, router, "/agents create new-bot", "kode home directory is not configured")
}

func TestSlashAgentsWithoutModelRouter(t *testing.T) {
	t.Parallel()

	ws, cat, router := newAgentsSlashFixture(t, nil, nil, nil, func(o *slash.Options) { o.Models = nil })

	out := wantAgentsOutput(t, router, "/agents create team-bot",
		"created ~/.kode/agents/team-bot.md", "$EDITOR is not set", "[info] new or edited sub-agents")
	if strings.Contains(out, "[warn]") {
		t.Errorf("a fresh template must validate cleanly:\n%s", out)
	}
	userDir, _ := agentHome(ws)
	if _, err := os.Stat(filepath.Join(userDir, "team-bot.md")); err != nil {
		t.Fatalf("created file: %v", err)
	}
	if def, ok := cat.Lookup("team-bot"); !ok || def.EffectiveModelLabel() != "main" {
		t.Fatalf("catalog after create = (%+v, %v), want team-bot on main", def, ok)
	}
}

func TestSlashAgentsListShowsToolSetAndShadowing(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	approve := func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return true, nil }
	ws, _, router := newAgentsSlashFixture(t, picker, approve, nil)
	userDir, projectDir := agentHome(ws)

	writeAgentFile(t, filepath.Join(userDir, "quiet.md"), agentDoc("quiet", "tools: []\nmax_steps: 7\n"))
	writeAgentFile(t, filepath.Join(userDir, "shared.md"), agentDoc("shared", ""))
	writeAgentFile(t, filepath.Join(projectDir, "shared.md"), agentDoc("shared", ""))
	writeAgentFile(t, filepath.Join(projectDir, "proj-only.md"), agentDoc("proj-only", "read_only: true\n"))

	wantAgentsOutput(t, router, "/agents list",
		"quiet", "tools=none", "project · shadowed", "proj-only", "project · untrusted", "mode=read-only")

	out := wantAgentsOutput(t, router, "/agents show quiet", "max_steps:   7", "tools:       none")
	if strings.Contains(out, "UNTRUSTED") {
		t.Errorf("a user agent must not be shown untrusted:\n%s", out)
	}

	// --project only looks at the repository, so a user agent is unknown there.
	wantAgentsError(t, router, "/agents show quiet --project",
		`no custom sub-agent named "quiet"`, "/agents lists discovered agents")
	wantAgentsError(t, router, "/agents show ghost", `no custom sub-agent named "ghost"`)

	// Once trusted, a project copy of a user agent says who wins.
	wantAgentsOutput(t, router, "/agents trust", "trusted 2 project sub-agent(s)")
	wantAgentsOutput(t, router, "/agents show shared --project", "SHADOWED by user agent", "shared.md")
}

func TestSlashAgentsTrustNothingToTrust(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	_, _, router := newAgentsSlashFixture(t, picker, func(context.Context, ui.ProjectAgentsPrompt) (bool, error) {
		t.Error("approval must not be asked for when there is nothing to trust")
		return false, nil
	}, nil)

	wantAgentsOutput(t, router, "/agents trust", "no project sub-agents found in .kode/agents")
	if picker.calls != 0 {
		t.Errorf("the picker was opened %d times", picker.calls)
	}
}

func TestSlashAgentsTrustNeedsATerminal(t *testing.T) {
	t.Parallel()

	alwaysTrust := func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return true, nil }
	cases := []struct {
		name    string
		picker  slash.SessionPicker
		approve func(context.Context, ui.ProjectAgentsPrompt) (bool, error)
	}{
		{"no picker", nil, alwaysTrust},
		{"picker cannot answer", &scriptedAgentsPicker{}, alwaysTrust},
		{"no approval dialog", &scriptedAgentsPicker{interactive: true}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws, cat, router := newAgentsSlashFixture(t, tc.picker, tc.approve, nil)
			_, projectDir := agentHome(ws)
			writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))

			wantAgentsError(t, router, "/agents trust", "can only be trusted from an interactive terminal")
			if cat.ProjectTrustState() == agent.AgentTrustTrusted {
				t.Fatal("project agents became trusted without an approval dialog")
			}
		})
	}
}

func TestSlashAgentsTrustDialogOutcomes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		approve func(context.Context, ui.ProjectAgentsPrompt) (bool, error)
		wantOut string
		wantErr string
	}{
		{
			name:    "declined",
			approve: func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return false, nil },
			wantOut: "project sub-agents trust declined",
		},
		{
			name:    "interrupted",
			approve: func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return false, ui.ErrInputInterrupted },
			wantOut: "cancelled",
		},
		{
			name: "dialog failed",
			approve: func(context.Context, ui.ProjectAgentsPrompt) (bool, error) {
				return false, errors.New("dialog collapsed")
			},
			wantErr: "dialog collapsed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws, cat, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true}, tc.approve, nil)
			userDir, projectDir := agentHome(ws)
			writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
			writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))

			if tc.wantErr != "" {
				wantAgentsError(t, router, "/agents trust", tc.wantErr)
			} else {
				wantAgentsOutput(t, router, "/agents trust", tc.wantOut)
			}
			if cat.ProjectTrustState() == agent.AgentTrustTrusted {
				t.Fatal("project agents became trusted without an approval")
			}
		})
	}
}

func TestSlashAgentsTrustApproved(t *testing.T) {
	t.Parallel()

	var prompt ui.ProjectAgentsPrompt
	approve := func(_ context.Context, req ui.ProjectAgentsPrompt) (bool, error) {
		prompt = req
		return true, nil
	}
	ws, cat, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true}, approve, nil)
	userDir, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
	writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"),
		agentDoc("proj-bot", "read_only: true\ntools:\n  - read_file\n"))

	wantAgentsOutput(t, router, "/agents trust", "trusted 1 project sub-agent(s)", "/clear")
	if len(prompt.Agents) != 1 || !strings.Contains(prompt.Agents[0], "proj-bot (model=main, read-only, tools=read_file)") {
		t.Fatalf("approval dialog rows = %q, want only the project agent", prompt.Agents)
	}
	if prompt.WorktreeRoot != ws.WorktreeRoot {
		t.Errorf("approval dialog worktree = %q, want %q", prompt.WorktreeRoot, ws.WorktreeRoot)
	}
	if len(prompt.Prompts) != 1 || !strings.Contains(prompt.Prompts[0], "Body of proj-bot.") {
		t.Errorf("approval dialog prompts = %q, want the agent body", prompt.Prompts)
	}
	if len(cat.Active()) != 2 {
		t.Fatalf("active agents after trust = %+v, want mine and proj-bot", cat.Active())
	}

	wantAgentsOutput(t, router, "/agents trust", "already trusted")
}

func TestSlashAgentsTrustUnparsableProjectAgents(t *testing.T) {
	t.Parallel()

	var prompt ui.ProjectAgentsPrompt
	approve := func(_ context.Context, req ui.ProjectAgentsPrompt) (bool, error) {
		prompt = req
		return true, nil
	}
	ws, cat, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true}, approve, nil)
	_, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(projectDir, "broken-bot.md"),
		"---\nname: broken-bot\ndescription: \"\"\n---\nBody.\n")

	wantAgentsOutput(t, router, "/agents trust", "trusted 0 project sub-agent(s)")
	digest := cat.ProjectDigest()
	if digest == "" {
		t.Fatal("a project file that does not parse still has a digest")
	}
	if len(prompt.Agents) != 1 || !strings.Contains(prompt.Agents[0], ".kode/agents/*.md (digest "+digest[:12]+")") {
		t.Fatalf("approval dialog rows = %q, want the digest placeholder", prompt.Agents)
	}
	if len(prompt.Prompts) != 0 {
		t.Errorf("approval dialog carried prompts for unparsable agents: %q", prompt.Prompts)
	}
}

func TestSlashAgentsTrustRecordFailures(t *testing.T) {
	t.Parallel()

	t.Run("the record cannot be written", func(t *testing.T) {
		t.Parallel()
		ws, _, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true},
			func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return true, nil }, nil)
		_, projectDir := agentHome(ws)
		writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))
		// A file where ~/.kode/projects belongs leaves the record nowhere to go.
		if err := os.WriteFile(filepath.Join(ws.HomeDir, "projects"), []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantAgentsError(t, router, "/agents trust", "create trust dir")
	})

	t.Run("the catalog cannot reload after saving", func(t *testing.T) {
		t.Parallel()
		var ws config.WorkspacePaths
		approve := func(context.Context, ui.ProjectAgentsPrompt) (bool, error) {
			if err := os.RemoveAll(ws.WorktreeRoot); err != nil {
				t.Errorf("remove worktree: %v", err)
			}
			return true, nil
		}
		built, _, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true}, approve, nil)
		ws = built
		_, projectDir := agentHome(ws)
		writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))

		wantAgentsError(t, router, "/agents trust", "stat worktree")
	})

	t.Run("the record cannot be removed", func(t *testing.T) {
		t.Parallel()
		ws, _, router := newAgentsSlashFixture(t, &scriptedAgentsPicker{interactive: true},
			func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return true, nil }, nil)
		_, projectDir := agentHome(ws)
		writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))
		if err := os.MkdirAll(filepath.Join(config.ProjectAgentsTrustPath(ws), "kept"), 0o700); err != nil {
			t.Fatal(err)
		}
		wantAgentsError(t, router, "/agents untrust", "remove project agents trust file")
	})
}

func TestSlashAgentsReportAnUnreadableCatalog(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
	userDir, _ := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
	if err := os.RemoveAll(ws.WorktreeRoot); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"/agents", "/agents list", "/agents show mine", "/agents mine", "/agents trust"} {
		wantAgentsError(t, router, line, "stat worktree")
	}
}
