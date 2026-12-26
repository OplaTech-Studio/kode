package slash_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type scriptedAgentsPicker struct {
	interactive bool
	picks       []int
	keys        []rune
	lines       []string
	confirms    []bool
	pickIdx     int
	lineIdx     int
	confirmIdx  int
	// calls counts the picker dialogs opened so far; seen holds the rows of
	// the last one and titles every title asked, so a test can check what the
	// user was shown.
	calls  int
	seen   []ui.PickItem
	titles []string
	// pickErr fails the picker: always when failPickAt is 0, otherwise only on
	// that 1-based call. lineErr fails every AskLine.
	pickErr    error
	failPickAt int
	lineErr    error
}

func (s *scriptedAgentsPicker) CanAnswer() bool { return s.interactive }

func (s *scriptedAgentsPicker) Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, _, ok, err := s.PickKey(ctx, title, items)
	return idx, ok, err
}

func (s *scriptedAgentsPicker) PickKey(_ context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	s.calls++
	s.seen = items
	s.titles = append(s.titles, title)
	if s.pickErr != nil && (s.failPickAt == 0 || s.failPickAt == s.calls) {
		return 0, 0, false, s.pickErr
	}
	if s.pickIdx >= len(s.picks) || len(items) == 0 {
		return 0, 0, false, nil
	}
	idx := s.picks[s.pickIdx]
	var k rune
	if s.pickIdx < len(s.keys) {
		k = s.keys[s.pickIdx]
	}
	s.pickIdx++
	if idx < 0 || idx >= len(items) {
		return 0, 0, false, nil
	}
	return idx, k, true, nil
}

func (s *scriptedAgentsPicker) Confirm(_ context.Context, _ string) (bool, error) {
	if s.confirmIdx >= len(s.confirms) {
		return false, nil
	}
	v := s.confirms[s.confirmIdx]
	s.confirmIdx++
	return v, nil
}

func (s *scriptedAgentsPicker) AskLine(_ context.Context, _, _ string) (string, bool, error) {
	if s.lineErr != nil {
		return "", false, s.lineErr
	}
	if s.lineIdx >= len(s.lines) {
		return "", false, nil
	}
	v := s.lines[s.lineIdx]
	s.lineIdx++
	return v, true, nil
}

func (*scriptedAgentsPicker) AskSecret(_ context.Context, _ string) (config.Secret, bool, error) {
	return config.Secret{}, false, nil
}

func newAgentsSlashFixture(
	t *testing.T,
	picker slash.SessionPicker,
	approve func(context.Context, ui.ProjectAgentsPrompt) (bool, error),
	editFn func(context.Context, string) (bool, string, error),
	tweaks ...func(*slash.Options),
) (config.WorkspacePaths, *agent.CustomAgentsCatalog, *slash.Router) {
	t.Helper()
	base := t.TempDir()
	workDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(workDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = filepath.Join(base, "home")

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	llmRouter := newTestLLMRouter(t, false)
	cat, err := agent.LoadCustomAgents(agent.CustomAgentsOptions{
		Workspace:      ws,
		WorkspaceRoot:  wsRoot,
		ModelsSnapshot: llmRouter.ModelsSnapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := slash.Options{
		Models:        llmRouter,
		Workspace:     ws,
		Agents:        cat,
		Picker:        picker,
		ApproveAgents: approve,
		EditAgentFile: editFn,
	}
	for _, tweak := range tweaks {
		if tweak != nil {
			tweak(&opts)
		}
	}
	return ws, cat, slash.NewRouter(opts)
}

func TestSlashAgentsListShowHelpAndTermSafeEscaping(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)

	helpRes, err := router.Dispatch(context.Background(), "/help")
	if err != nil || !strings.Contains(helpRes.Output, "/agents") {
		t.Fatalf("/help missing /agents: err=%v out=%s", err, helpRes.Output)
	}

	userAgents := filepath.Join(ws.HomeDir, "agents")
	projAgents := filepath.Join(ws.WorktreeRoot, ".kode", "agents")
	if err := os.MkdirAll(userAgents, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projAgents, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userAgents, "reviewer.md"), []byte(`---
name: reviewer
description: Review Go changes
model: fast
read_only: true
tools:
  - read_file
  - grep
---
Check boundaries and error handling.
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projAgents, "untrusted-bot.md"), []byte("---\nname: untrusted-bot\ndescription: \"Project bot \\x1b]52;c;ZXY=\\x07\"\n---\nBody \x1b[31mred\x1b[0m\u202ehidden\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	listRes, err := router.Dispatch(context.Background(), "/agents")
	if err != nil {
		t.Fatalf("/agents: %v", err)
	}
	for _, want := range []string{
		"reviewer",
		"user · trusted",
		"model=fast",
		"mode=read-only",
		"tools=grep,read_file",
		"untrusted-bot",
		"project · untrusted",
	} {
		if !strings.Contains(listRes.Output, want) {
			t.Errorf("/agents output missing %q:\n%s", want, listRes.Output)
		}
	}
	if strings.ContainsRune(listRes.Output, '\x1b') || strings.ContainsRune(listRes.Output, '\u202e') {
		t.Fatalf("/agents output leaked raw terminal escape or bidi control:\n%q", listRes.Output)
	}

	showRes, err := router.Dispatch(context.Background(), "/agent show untrusted-bot")
	if err != nil {
		t.Fatalf("/agent show untrusted-bot: %v", err)
	}
	if !strings.Contains(showRes.Output, "UNTRUSTED") || strings.ContainsRune(showRes.Output, '\x1b') || strings.ContainsRune(showRes.Output, '\u202e') {
		t.Fatalf("/agent show output unsafe or missing UNTRUSTED banner:\n%q", showRes.Output)
	}

	docRes, err := router.Dispatch(context.Background(), "/doctor")
	if err != nil || !strings.Contains(docRes.Output, "[warn] agents:") {
		t.Fatalf("/doctor missing agents warning: err=%v out=%s", err, docRes.Output)
	}
}

func TestSlashAgentsCreateEditTrustAndPathSafety(t *testing.T) {
	t.Parallel()

	t.Run("create and edit enforce 0600 reject traversal symlinks and open editor or fallback", func(t *testing.T) {
		t.Parallel()
		var editedPaths []string
		editFn := func(_ context.Context, p string) (bool, string, error) {
			editedPaths = append(editedPaths, p)
			raw, err := os.ReadFile(p)
			if err != nil {
				return false, "", err
			}
			updated := strings.Replace(string(raw), "Describe this sub-agent's role", "Focus on race conditions and tests", 1)
			if err := os.WriteFile(p, []byte(updated), 0o600); err != nil {
				return false, "", err
			}
			return true, "edited in fake-editor", nil
		}

		ws, cat, router := newAgentsSlashFixture(t, nil, nil, editFn)

		for _, invalid := range []string{"main", "task", "explore_codebase", "../evil", "../../.env", "bad/name"} {
			if _, err := router.Dispatch(context.Background(), "/agents create "+invalid); err == nil {
				t.Errorf("/agents create %q succeeded, want rejection", invalid)
			}
		}

		res, err := router.Dispatch(context.Background(), "/agents create test-helper")
		if err != nil {
			t.Fatalf("/agents create test-helper: %v", err)
		}
		if !strings.Contains(res.Output, "edited in fake-editor") || !strings.Contains(res.Output, "/clear") {
			t.Fatalf("unexpected create output:\n%s", res.Output)
		}

		createdPath := filepath.Join(ws.HomeDir, "agents", "test-helper.md")
		info, err := os.Lstat(createdPath)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("created file stat = (%v, %v), want regular 0600", info, err)
		}
		if len(editedPaths) != 1 || editedPaths[0] != createdPath {
			t.Fatalf("editedPaths = %v, want [%s]", editedPaths, createdPath)
		}
		def, ok := cat.Lookup("test-helper")
		if !ok || !strings.Contains(def.Body, "Focus on race conditions") {
			t.Fatalf("catalog did not reload edited body: %+v (ok=%v)", def, ok)
		}

		// Duplicate create must fail rather than overwrite.
		if _, err := router.Dispatch(context.Background(), "/agents create test-helper"); err == nil {
			t.Fatal("duplicate /agents create must fail")
		}

		// Replacing target with a symlink must cause /agents edit to refuse.
		_ = os.Remove(createdPath)
		outside := filepath.Join(t.TempDir(), "target.md")
		_ = os.WriteFile(outside, []byte("secret"), 0o600)
		if err := os.Symlink(outside, createdPath); err != nil {
			t.Fatal(err)
		}
		if _, err := router.Dispatch(context.Background(), "/agents edit test-helper"); err == nil {
			t.Fatal("expected /agents edit to refuse symlinked agent file")
		}

		// Symlinked .kode/agents directory must be refused by /agents create --project.
		if err := os.MkdirAll(filepath.Join(ws.WorktreeRoot, ".kode"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), filepath.Join(ws.WorktreeRoot, ".kode", "agents")); err != nil {
			t.Fatal(err)
		}
		if _, err := router.Dispatch(context.Background(), "/agents create proj-helper --project"); err == nil {
			t.Fatal("expected /agents create --project to refuse symlinked .kode/agents directory")
		}
	})

	t.Run("fallback notice when EDITOR is unset and trust untrust interactive flow", func(t *testing.T) {
		t.Parallel()
		picker := &scriptedAgentsPicker{
			interactive: true,
			// 1st /agents picker call: pick "Create..." row (index 0 when empty) -> AskLine "doc-writer" -> Pick project scope (index 1)
			picks: []int{0, 1},
			lines: []string{"doc-writer"},
		}
		var promptSeen ui.ProjectAgentsPrompt
		approve := func(_ context.Context, req ui.ProjectAgentsPrompt) (bool, error) {
			promptSeen = req
			return true, nil
		}
		ws, cat, router := newAgentsSlashFixture(t, picker, approve, nil)

		createOut, err := router.Dispatch(context.Background(), "/agents")
		if err != nil {
			t.Fatalf("interactive /agents create: %v", err)
		}
		if !strings.Contains(createOut.Output, "$EDITOR is not set") || !strings.Contains(createOut.Output, "/agents trust") {
			t.Fatalf("expected clean fallback notice and trust hint, got:\n%s", createOut.Output)
		}
		projFile := filepath.Join(ws.WorktreeRoot, ".kode", "agents", "doc-writer.md")
		if info, err := os.Lstat(projFile); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("project agent file stat = %v (%v), want 0600", info, err)
		}
		// Creating one project agent must NOT auto-trust .kode/agents before explicit /agents trust!
		if len(cat.Active()) != 0 {
			t.Fatalf("project agent became active before /agents trust: %+v", cat.Active())
		}

		trustOut, err := router.Dispatch(context.Background(), "/agents trust")
		if err != nil {
			t.Fatalf("/agents trust: %v", err)
		}
		if !strings.Contains(trustOut.Output, "trusted 1 project sub-agent") || len(promptSeen.Agents) != 1 {
			t.Fatalf("unexpected trust result: %q, prompt=%+v", trustOut.Output, promptSeen)
		}
		if len(promptSeen.Prompts) != 1 || strings.TrimSpace(promptSeen.Prompts[0]) == "" {
			t.Fatalf("trust dialog must carry the agent's prompt body for preview, got %q", promptSeen.Prompts)
		}
		if len(cat.Active()) != 1 || cat.Active()[0].Name != "doc-writer" {
			t.Fatalf("expected doc-writer active after /agents trust, got %+v", cat.Active())
		}

		untrustOut, err := router.Dispatch(context.Background(), "/agents untrust")
		if err != nil || !strings.Contains(untrustOut.Output, "revoked trust") {
			t.Fatalf("/agents untrust = (%+v, %v)", untrustOut, err)
		}
		if len(cat.Active()) != 0 {
			t.Fatalf("expected 0 active project agents after untrust, got %+v", cat.Active())
		}
	})
}
