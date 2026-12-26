package agent_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// newAgentWorkspace builds a workspace with a repository worktree and a kode
// home below one canonical temp directory.
func newAgentWorkspace(t *testing.T) config.WorkspacePaths {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")
	home := filepath.Join(base, "home")
	kodeHome := filepath.Join(home, ".kode")
	for _, dir := range []string{worktree, kodeHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return config.WorkspacePaths{
		UserHomeDir:     home,
		HomeDir:         kodeHome,
		CWD:             worktree,
		WorktreeRoot:    worktree,
		ProjectRoot:     worktree,
		ProjectStateDir: filepath.Join(kodeHome, "projects", "repo"),
	}
}

func loadAgentCatalog(t *testing.T, opts agent.CustomAgentsOptions) *agent.CustomAgentsCatalog {
	t.Helper()
	cat, err := agent.LoadCustomAgents(opts)
	if err != nil {
		t.Fatalf("LoadCustomAgents: %v", err)
	}
	return cat
}

func agentNames(list []agent.CustomAgent) []string {
	names := make([]string, 0, len(list))
	for _, a := range list {
		names = append(names, a.Name)
	}
	return names
}

// A definition missing its name takes the file slug, duplicate tools collapse,
// and every malformed frontmatter, tools list, step cap or body fails closed
// with a message naming what was wrong.
func TestParseCustomAgentMarkdownValidation(t *testing.T) {
	t.Parallel()

	t.Run("name falls back to the file slug and duplicate tools collapse", func(t *testing.T) {
		t.Parallel()
		raw := "---\ndescription: Falls back to its slug\ntools:\n  - read_file\n  - glob\n  - read_file\n---\nInspect the repository.\n"
		def, warnings, err := agent.ParseCustomAgentMarkdown(raw, "fallback-slug", config.ModelsConfig{})
		if err != nil {
			t.Fatalf("ParseCustomAgentMarkdown: %v", err)
		}
		if def.Name != "fallback-slug" {
			t.Errorf("Name = %q, want fallback-slug", def.Name)
		}
		if !slices.Equal(def.Tools, []string{"glob", "read_file"}) {
			t.Errorf("Tools = %v, want [glob read_file]", def.Tools)
		}
		if !def.HasTools {
			t.Error("HasTools = false, want true for an explicit tools list")
		}
		if len(warnings) != 0 {
			t.Errorf("warnings = %v, want none", warnings)
		}
		if def.Body != "Inspect the repository." {
			t.Errorf("Body = %q, want trimmed instructions", def.Body)
		}
	})

	t.Run("malformed definitions are rejected", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			raw     string
			wantErr string
		}{
			{
				name:    "empty tools entry",
				raw:     "---\nname: a\ndescription: d\ntools:\n  - read_file\n  - \"\"\n---\nBody.\n",
				wantErr: "tools list must not contain empty tool names",
			},
			{
				name:    "tool name with a separator",
				raw:     "---\nname: a\ndescription: d\ntools:\n  - read/file\n---\nBody.\n",
				wantErr: "invalid tool name \"read/file\" in tools allowlist",
			},
			{
				name:    "overlong tool name",
				raw:     "---\nname: a\ndescription: d\ntools:\n  - " + strings.Repeat("t", 129) + "\n---\nBody.\n",
				wantErr: "invalid tool name",
			},
			{
				name:    "zero max_steps",
				raw:     "---\nname: a\ndescription: d\nmax_steps: 0\n---\nBody.\n",
				wantErr: "max_steps must be at least 1",
			},
			{
				name:    "negative max_steps",
				raw:     "---\nname: a\ndescription: d\nmax_steps: -4\n---\nBody.\n",
				wantErr: "max_steps must be at least 1",
			},
			{
				name:    "blank body",
				raw:     "---\nname: a\ndescription: d\n---\n\n  \n",
				wantErr: "agent instructions body must not be empty",
			},
			{
				name:    "empty frontmatter",
				raw:     "---\n---\nBody.\n",
				wantErr: "empty YAML frontmatter; description is required",
			},
			{
				name:    "two YAML documents",
				raw:     "---\nname: a\ndescription: d\n--- {name: b}\n---\nBody.\n",
				wantErr: "frontmatter must contain a single YAML document",
			},
			{
				name:    "broken trailing YAML",
				raw:     "---\nname: a\ndescription: d\n...\nname: [\n---\nBody.\n",
				wantErr: "frontmatter trailing content:",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, _, err := agent.ParseCustomAgentMarkdown(tc.raw, "unused-slug", config.ModelsConfig{})
				if err == nil {
					t.Fatalf("ParseCustomAgentMarkdown accepted %q, want error %q", tc.raw, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
			})
		}
	})
}

// The description that reaches the task tool spec is one plain line without
// escapes, folded at control whitespace and cut to 240 runes.
func TestParseCustomAgentMarkdownDescriptionIsSingleSafeLine(t *testing.T) {
	t.Parallel()

	t.Run("control whitespace folds and escapes disappear", func(t *testing.T) {
		t.Parallel()
		raw := "---\nname: tidy\ndescription: \"Tab\\tand\\nnewline\\r\\nhere\\u001b[31m and \\u200bzero width\"\n---\nBody.\n"
		def, _, err := agent.ParseCustomAgentMarkdown(raw, "tidy", config.ModelsConfig{})
		if err != nil {
			t.Fatalf("ParseCustomAgentMarkdown: %v", err)
		}
		want := "Tab and newline here[31m and zero width"
		if def.Description != want {
			t.Errorf("Description = %q, want %q", def.Description, want)
		}
	})

	t.Run("long description is cut at the rune limit", func(t *testing.T) {
		t.Parallel()
		raw := "---\nname: long\ndescription: " + strings.Repeat("é", agent.MaxCustomAgentDescRunes+60) + "\n---\nBody.\n"
		def, _, err := agent.ParseCustomAgentMarkdown(raw, "long", config.ModelsConfig{})
		if err != nil {
			t.Fatalf("ParseCustomAgentMarkdown: %v", err)
		}
		want := strings.Repeat("é", agent.MaxCustomAgentDescRunes-3) + "..."
		if def.Description != want {
			t.Errorf("Description = %q, want %d runes ending in ...", def.Description, agent.MaxCustomAgentDescRunes)
		}
	})
}

// A user agent is framed by the task core prompt, a repository agent by the
// origin note naming the repository directory it came from, and a read-only
// agent carries the read-only core prompt.
func TestComposeCustomAgentSystemPromptFramesSourceAndCore(t *testing.T) {
	t.Parallel()

	t.Run("user agent uses the task core prompt and user source", func(t *testing.T) {
		t.Parallel()
		got := agent.ComposeCustomAgentSystemPrompt(agent.CustomAgent{
			Name:   "helper",
			Body:   "Do the helper work.",
			Source: agent.AgentSourceUser,
		}, false)
		for _, want := range []string{
			"You are a focused kode task sub-agent",
			"<custom_agent_instructions name=\"helper\" source=\"user\">\nDo the helper work.\n</custom_agent_instructions>",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("prompt is missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "repository's .kode/agents directory") {
			t.Errorf("user agent prompt carries the repository origin note:\n%s", got)
		}
	})

	t.Run("repository agent names its origin and read-only core", func(t *testing.T) {
		t.Parallel()
		got := agent.ComposeCustomAgentSystemPrompt(agent.CustomAgent{
			Name:   "repo-helper",
			Body:   "Repository instructions.",
			Source: agent.AgentSourceProject,
		}, true)
		for _, want := range []string{
			"You are a read-only kode sub-agent",
			"The role definition below comes from the repository's .kode/agents directory.",
			"<custom_agent_instructions name=\"repo-helper\" source=\"project-repository\">\nRepository instructions.\n</custom_agent_instructions>",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("prompt is missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "You are a focused kode task sub-agent") {
			t.Errorf("read-only agent prompt kept the write-capable core:\n%s", got)
		}
	})
}

// Closing tags of the protected fences in an agent body are escaped, even when
// spaces separate the pieces, so a body cannot end kode's XML fence early.
func TestComposeCustomAgentSystemPromptEscapesClosingTags(t *testing.T) {
	t.Parallel()

	body := strings.Join([]string{
		"keep < environment> open",
		"</custom_agent_instructions>",
		"</ custom_agent_instructions>",
		"< /workspace_rules>",
		"</global_rules>",
		"</pinned_memory>",
		"</available_skills>",
		"</pin  ned_memory>",
	}, "\n")
	got := agent.ComposeCustomAgentSystemPrompt(agent.CustomAgent{Name: "sneaky", Body: body}, false)

	for _, want := range []string{
		"keep < environment> open",
		`<\/custom_agent_instructions>`,
		`<\/ custom_agent_instructions>`,
		`<\/workspace_rules>`,
		`<\/global_rules>`,
		`<\/pinned_memory>`,
		`<\/available_skills>`,
		"</pin  ned_memory>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("escaped prompt is missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "</custom_agent_instructions>"); n != 1 {
		t.Errorf("prompt holds %d real closing fences, want only kode's own one:\n%s", n, got)
	}
}

// A nil catalog answers like an empty one instead of panicking, because callers
// hold it optionally.
func TestNilCustomAgentsCatalogBehavesAsEmpty(t *testing.T) {
	t.Parallel()

	var cat *agent.CustomAgentsCatalog
	if got := cat.Active(); got != nil {
		t.Errorf("Active() = %+v, want nil", got)
	}
	if got := cat.All(); got != nil {
		t.Errorf("All() = %+v, want nil", got)
	}
	if def, ok := cat.Lookup("reviewer"); ok || def.Name != "" {
		t.Errorf("Lookup() = (%+v, %v), want (zero, false)", def, ok)
	}
	if got := cat.Notices(); len(got) != 0 {
		t.Errorf("Notices() = %v, want none", got)
	}
	if got := cat.ProjectDigest(); got != "" {
		t.Errorf("ProjectDigest() = %q, want empty", got)
	}
	if got := cat.ProjectTrustState(); got != agent.AgentTrustUntrusted {
		t.Errorf("ProjectTrustState() = %q, want %q", got, agent.AgentTrustUntrusted)
	}
	if err := cat.Reload(); err != nil {
		t.Errorf("Reload() = %v, want nil", err)
	}
}

// A user agents path that is a broken symlink, a regular file or over the
// entry cap is reported as a notice and never fails the load.
func TestCustomAgentsUserAgentsDirectoryNotices(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		setup    func(t *testing.T, ws config.WorkspacePaths)
		wantNote func(ws config.WorkspacePaths) string
	}{
		{
			name: "agents path is a broken symlink",
			setup: func(t *testing.T, ws config.WorkspacePaths) {
				if err := os.Symlink(filepath.Join(filepath.Dir(ws.HomeDir), "missing-agents"), filepath.Join(ws.HomeDir, "agents")); err != nil {
					t.Fatal(err)
				}
			},
			wantNote: func(ws config.WorkspacePaths) string {
				return "user agents dir " + filepath.Join(ws.HomeDir, "agents") + " skipped:"
			},
		},
		{
			name: "agents path is a regular file",
			setup: func(t *testing.T, ws config.WorkspacePaths) {
				if err := os.WriteFile(filepath.Join(ws.HomeDir, "agents"), []byte("not a directory\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantNote: func(ws config.WorkspacePaths) string {
				return "user agents dir " + filepath.Join(ws.HomeDir, "agents") + " skipped: not a directory"
			},
		},
		{
			name: "agents directory has too many entries",
			setup: func(t *testing.T, ws config.WorkspacePaths) {
				agents := filepath.Join(ws.HomeDir, "agents")
				if err := os.MkdirAll(agents, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range agent.MaxCustomAgentsDirEntries + 1 {
					if err := os.WriteFile(filepath.Join(agents, fmt.Sprintf("extra-%03d.md", i)), []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
			wantNote: func(ws config.WorkspacePaths) string {
				return fmt.Sprintf("user agents dir %s skipped: more than %d entries", filepath.Join(ws.HomeDir, "agents"), agent.MaxCustomAgentsDirEntries)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws := newAgentWorkspace(t)
			tc.setup(t, ws)
			cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
			if n := len(cat.All()); n != 0 {
				t.Errorf("All() has %d agents, want none", n)
			}
			notices := strings.Join(cat.Notices(), "\n")
			if want := tc.wantNote(ws); !strings.Contains(notices, want) {
				t.Errorf("notices = %q, want it to contain %q", notices, want)
			}
		})
	}
}

// No kode home means no user tier, a workspace without a worktree root still
// loads the user tier, and a worktree root that vanished fails the load.
func TestCustomAgentsUserTierWithoutProjectRoot(t *testing.T) {
	t.Parallel()

	t.Run("no kode home means no user tier", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		ws.HomeDir = ""
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
		if n := len(cat.All()); n != 0 {
			t.Errorf("All() has %d agents, want none", n)
		}
		if notes := cat.Notices(); len(notes) != 0 {
			t.Errorf("Notices() = %v, want none", notes)
		}
	})

	t.Run("workspace without a worktree root loads the user tier alone", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		writeAgentFile(t, filepath.Join(ws.HomeDir, "agents"), "standalone.md",
			"---\nname: standalone\ndescription: Works from the kode home alone\n---\nStandalone body.\n")
		ws.WorktreeRoot = ""
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws})
		if names := agentNames(cat.Active()); !slices.Equal(names, []string{"standalone"}) {
			t.Errorf("Active() = %v, want [standalone]", names)
		}
		if got := cat.ProjectDigest(); got != "" {
			t.Errorf("ProjectDigest() = %q, want empty without a worktree", got)
		}
		if notes := cat.Notices(); len(notes) != 0 {
			t.Errorf("Notices() = %v, want none", notes)
		}
	})

	t.Run("vanished worktree root fails the load", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		ws.WorktreeRoot = filepath.Join(ws.WorktreeRoot, "deleted")
		_, err := agent.LoadCustomAgents(agent.CustomAgentsOptions{Workspace: ws})
		if err == nil {
			t.Fatal("LoadCustomAgents succeeded with a missing worktree root, want error")
		}
		if !strings.Contains(err.Error(), "stat worktree") {
			t.Errorf("error = %q, want it to name the stat failure", err.Error())
		}
	})
}

// The first user file defining a name wins, a file without a name uses its
// slug, and a file symlinked outside the agents directory is skipped.
func TestCustomAgentsUserFilesFallbackDuplicateAndEscape(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	dir := filepath.Join(ws.HomeDir, "agents")
	writeAgentFile(t, dir, "a-first.md", "---\nname: shared\ndescription: First definition\n---\nFirst body.\n")
	writeAgentFile(t, dir, "b-second.md", "---\nname: shared\ndescription: Second definition\n---\nSecond body.\n")
	writeAgentFile(t, dir, "c-no-name.md", "---\ndescription: Uses its file slug\n---\nSlug body.\n")
	outside := writeAgentFile(t, filepath.Join(t.TempDir(), "elsewhere"), "outside.md",
		"---\nname: outside\ndescription: Outside file\n---\nOutside body.\n")
	if err := os.Symlink(outside, filepath.Join(dir, "d-escape.md")); err != nil {
		t.Fatal(err)
	}

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
	active := cat.Active()
	if names := agentNames(active); !slices.Equal(names, []string{"c-no-name", "shared"}) {
		t.Fatalf("Active() = %v, want [c-no-name shared]", names)
	}
	if active[0].Body != "Slug body." {
		t.Errorf("fallback-named agent body = %q, want Slug body.", active[0].Body)
	}
	if active[1].Body != "First body." {
		t.Errorf("shared agent body = %q, want the first definition", active[1].Body)
	}
	canonHome, err := filepath.EvalSymlinks(ws.HomeDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(canonHome, "agents", "a-first.md"); active[1].DisplayPath != want {
		t.Errorf("shared DisplayPath = %q, want %q", active[1].DisplayPath, want)
	}
	if _, ok := cat.Lookup("outside"); ok {
		t.Error("agent symlinked outside the agents directory loaded")
	}
	notices := strings.Join(cat.Notices(), "\n")
	for _, want := range []string{
		`user agent "shared" (` + filepath.Join(canonHome, "agents", "b-second.md") + `) ignored: already defined by ` + filepath.Join(canonHome, "agents", "a-first.md"),
		"d-escape.md skipped: symlink resolves outside",
	} {
		if !strings.Contains(notices, want) {
			t.Errorf("notices = %q, want it to contain %q", notices, want)
		}
	}
}

// User agent definitions that land in git metadata, either the whole directory
// or one file through a nested clone, are refused with a notice.
func TestCustomAgentsUserTierRefusesGitMetadata(t *testing.T) {
	t.Parallel()

	t.Run("agents directory resolves into worktree git metadata", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		gitAgents := filepath.Join(ws.WorktreeRoot, ".git", "agents")
		writeAgentFile(t, gitAgents, "hidden.md", "---\nname: hidden\ndescription: Lives in git metadata\n---\nHidden body.\n")
		if err := os.Symlink(gitAgents, filepath.Join(ws.HomeDir, "agents")); err != nil {
			t.Fatal(err)
		}
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
		if n := len(cat.All()); n != 0 {
			t.Errorf("All() has %d agents, want none", n)
		}
		notices := strings.Join(cat.Notices(), "\n")
		if !strings.Contains(notices, "user agents dir") || !strings.Contains(notices, "skipped: resolves into git metadata") {
			t.Errorf("notices = %q, want a git metadata refusal", notices)
		}
	})

	t.Run("agent file resolving into a nested .git is skipped", func(t *testing.T) {
		t.Parallel()
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		homeRepo := filepath.Join(base, "home-repo")
		kodeHome := filepath.Join(homeRepo, ".kode")
		agentsDir := filepath.Join(kodeHome, "agents")
		for _, dir := range []string{filepath.Join(homeRepo, ".git"), agentsDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		writeAgentFile(t, agentsDir, "good.md", "---\nname: good\ndescription: Ordinary agent\n---\nGood body.\n")
		writeAgentFile(t, filepath.Join(agentsDir, ".git"), "evil.md", "---\nname: evil\ndescription: Nested clone agent\n---\nEvil body.\n")
		if err := os.Symlink(filepath.Join(".git", "evil.md"), filepath.Join(agentsDir, "evil.md")); err != nil {
			t.Fatal(err)
		}
		ws := config.WorkspacePaths{
			UserHomeDir:     base,
			HomeDir:         kodeHome,
			CWD:             homeRepo,
			WorktreeRoot:    homeRepo,
			ProjectRoot:     homeRepo,
			ProjectStateDir: filepath.Join(base, "state"),
		}
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, homeRepo)})
		if names := agentNames(cat.Active()); !slices.Equal(names, []string{"good"}) {
			t.Errorf("Active() = %v, want [good]", names)
		}
		notices := strings.Join(cat.Notices(), "\n")
		if !strings.Contains(notices, "evil.md skipped: resolves into git metadata") {
			t.Errorf("notices = %q, want the nested .git agent refused", notices)
		}
	})
}

// The project tier refuses a .kode directory that leaves the worktree, skips a
// dangling .kode/agents link silently, and reports a .kode/agents path that is
// a regular file as a notice.
func TestCustomAgentsProjectDirectoryProblems(t *testing.T) {
	t.Parallel()

	t.Run(".kode resolving outside the worktree is refused with a notice", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		outside := t.TempDir()
		writeAgentFile(t, filepath.Join(outside, "agents"), "escaped.md", "---\nname: escaped\ndescription: Outside repo\n---\nOutside body.\n")
		if err := os.Symlink(outside, filepath.Join(ws.WorktreeRoot, ".kode")); err != nil {
			t.Fatal(err)
		}
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
		if n := len(cat.All()); n != 0 {
			t.Errorf("All() has %d agents, want none", n)
		}
		notices := strings.Join(cat.Notices(), "\n")
		if !strings.Contains(notices, "project .kode directory skipped: resolves outside the worktree or into git metadata") {
			t.Errorf("notices = %q, want the .kode refusal", notices)
		}
	})

	t.Run("dangling .kode/agents link is skipped silently", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		if err := os.MkdirAll(filepath.Join(ws.WorktreeRoot, ".kode"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing-agents", filepath.Join(ws.WorktreeRoot, ".kode", "agents")); err != nil {
			t.Fatal(err)
		}
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
		if n := len(cat.All()); n != 0 {
			t.Errorf("All() has %d agents, want none", n)
		}
		if notes := cat.Notices(); len(notes) != 0 {
			t.Errorf("Notices() = %v, want none for a dangling agents link", notes)
		}
	})

	t.Run(".kode/agents that is a regular file is reported", func(t *testing.T) {
		t.Parallel()
		ws := newAgentWorkspace(t)
		if err := os.MkdirAll(filepath.Join(ws.WorktreeRoot, ".kode"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, ".kode", "agents"), []byte("plain\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
		if n := len(cat.All()); n != 0 {
			t.Errorf("All() has %d agents, want none", n)
		}
		notices := strings.Join(cat.Notices(), "\n")
		if !strings.Contains(notices, "project agents dir .kode/agents skipped: not a directory") {
			t.Errorf("notices = %q, want a not-a-directory notice", notices)
		}
	})
}

// Project agent files that cannot be read, are not regular files, carry NUL
// bytes or fail to parse are skipped with a notice, and one bad file never
// hides the good ones.
func TestCustomAgentsProjectFilesSkippedWithNotices(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	dir := filepath.Join(ws.WorktreeRoot, ".kode", "agents")
	writeAgentFile(t, dir, "good.md", "---\nname: good\ndescription: Good project agent\n---\nGood body.\n")
	writeAgentFile(t, dir, "empty.md", "")
	writeAgentFile(t, dir, "binary.md", "---\nname: binary\ndescription: Has a NUL\n---\nBody\x00more\n")
	writeAgentFile(t, dir, "broken-field.md", "---\nname: broken-field\ndescription: Unknown key\nallow_commands:\n  - rm\n---\nBody.\n")
	if err := os.Symlink("not-there.md", filepath.Join(dir, "gone.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.md"), 0o600); err != nil {
		t.Fatal(err)
	}

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
	if names := agentNames(cat.All()); !slices.Equal(names, []string{"good"}) {
		t.Errorf("All() = %v, want only the good agent", names)
	}
	notices := strings.Join(cat.Notices(), "\n")
	for _, want := range []string{
		"project agent .kode/agents/empty.md skipped: agent definition size 0 outside",
		"project agent .kode/agents/binary.md skipped: agent definition contains binary NUL byte",
		"project agent .kode/agents/broken-field.md skipped: frontmatter:",
		"project agent .kode/agents/gone.md skipped:",
		"project agent .kode/agents/pipe.md skipped: agent definition must be a regular file",
	} {
		if !strings.Contains(notices, want) {
			t.Errorf("notices = %q, want it to contain %q", notices, want)
		}
	}
}

// Warnings and duplicate names in the project tier are reported, and the first
// file stays the definition while the clamp is still visible on it.
func TestCustomAgentsProjectWarningsAndDuplicates(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	dir := filepath.Join(ws.WorktreeRoot, ".kode", "agents")
	writeAgentFile(t, dir, "a-dup.md", "---\nname: dup\ndescription: First project definition\nmax_steps: 1000\n---\nFirst body.\n")
	writeAgentFile(t, dir, "b-dup.md", "---\nname: dup\ndescription: Second project definition\n---\nSecond body.\n")

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
	def, ok := cat.Lookup("dup")
	if !ok {
		t.Fatal("Lookup(dup) found nothing")
	}
	if def.Body != "First body." {
		t.Errorf("dup body = %q, want the first file's body", def.Body)
	}
	if def.MaxSteps != agent.MaxCustomAgentSteps {
		t.Errorf("dup MaxSteps = %d, want clamped to %d", def.MaxSteps, agent.MaxCustomAgentSteps)
	}
	notices := strings.Join(cat.Notices(), "\n")
	for _, want := range []string{
		fmt.Sprintf(`project agent "dup" (.kode/agents/a-dup.md): max_steps 1000 capped to %d`, agent.MaxCustomAgentSteps),
		`project agent "dup" (.kode/agents/b-dup.md) ignored: already defined by .kode/agents/a-dup.md`,
	} {
		if !strings.Contains(notices, want) {
			t.Errorf("notices = %q, want it to contain %q", notices, want)
		}
	}
}

// Trusted project agents load and run without a caller-provided workspace root:
// the catalog opens the worktree itself and reports the trust state.
func TestCustomAgentsProjectAgentsLoadWithoutWorkspaceRoot(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	projPath := writeAgentFile(t, filepath.Join(ws.WorktreeRoot, ".kode", "agents"), "reviewer.md",
		"---\nname: reviewer\ndescription: Repository reviewer\n---\nReview changes.\n")
	trustProjectAgentFiles(t, ws, projPath)

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws})
	active := cat.Active()
	if len(active) != 1 || active[0].Name != "reviewer" {
		t.Fatalf("Active() = %+v, want the trusted project reviewer", active)
	}
	if active[0].Source != agent.AgentSourceProject || active[0].Trust != agent.AgentTrustTrusted {
		t.Errorf("reviewer source/trust = %q/%q, want project/trusted", active[0].Source, active[0].Trust)
	}
	if active[0].DisplayPath != ".kode/agents/reviewer.md" {
		t.Errorf("DisplayPath = %q, want .kode/agents/reviewer.md", active[0].DisplayPath)
	}
	if want := filepath.Join(ws.WorktreeRoot, ".kode", "agents", "reviewer.md"); active[0].AbsPath != want {
		t.Errorf("AbsPath = %q, want %q", active[0].AbsPath, want)
	}
	if cat.ProjectDigest() == "" {
		t.Error("ProjectDigest() is empty for a trusted project agent")
	}
	if got := cat.ProjectTrustState(); got != agent.AgentTrustTrusted {
		t.Errorf("ProjectTrustState() = %q, want %q", got, agent.AgentTrustTrusted)
	}
}

// A worktree root the catalog cannot open skips the project tier with a
// notice instead of failing the load.
func TestCustomAgentsProjectTierWithUnopenableWorktreeRoot(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	writeAgentFile(t, filepath.Join(ws.WorktreeRoot, ".kode", "agents"), "held.md",
		"---\nname: held\ndescription: Behind an unreadable worktree root\n---\nBody.\n")
	if err := os.Chmod(ws.WorktreeRoot, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ws.WorktreeRoot, 0o700) })

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws})
	names := agentNames(cat.All())
	if len(names) > 0 {
		// A process that may open the directory whatever its mode (root) still
		// sees the definition.
		if !slices.Equal(names, []string{"held"}) {
			t.Errorf("All() = %v, want [held]", names)
		}
		return
	}
	notices := strings.Join(cat.Notices(), "\n")
	if !strings.Contains(notices, "project agents dir .kode/agents skipped:") {
		t.Errorf("notices = %q, want the skipped project agents dir named", notices)
	}
	if !strings.Contains(notices, "permission denied") {
		t.Errorf("notices = %q, want the open failure named", notices)
	}
}

// The task tool spec caps the active list by agent count; agents that do not
// fit are omitted with a notice and stay reachable through the catalog, and a
// user agent always wins a name shared with a project agent.
func TestCustomAgentsActiveCountCapAndShadowing(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	userDir := filepath.Join(ws.HomeDir, "agents")
	// Files are written in descending name order, unrelated to the slugs they
	// declare, so discovery order differs from the catalog order.
	for i := range agent.MaxCustomAgents {
		name := fmt.Sprintf("agent-%03d", agent.MaxCustomAgents-1-i)
		writeAgentFile(t, userDir, fmt.Sprintf("file-%03d.md", i), "---\nname: "+name+"\ndescription: Small agent "+name+"\n---\nBody.\n")
	}
	projDir := filepath.Join(ws.WorktreeRoot, ".kode", "agents")
	zzz := writeAgentFile(t, projDir, "zzz.md", "---\nname: agent-zzz\ndescription: Trusted project agent\n---\nBody.\n")
	shadow := writeAgentFile(t, projDir, "shadow.md", "---\nname: agent-000\ndescription: Shadowed project copy\n---\nBody.\n")
	trustProjectAgentFiles(t, ws, zzz, shadow)

	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
	names := agentNames(cat.Active())
	if len(names) != agent.MaxCustomAgents {
		t.Fatalf("Active() has %d agents, want the %d that fit", len(names), agent.MaxCustomAgents)
	}
	if !slices.IsSorted(names) {
		t.Errorf("Active() names are not sorted: %v", names)
	}
	if slices.Contains(names, "agent-zzz") {
		t.Errorf("Active() = %v, want the project agent omitted by the count cap", names)
	}
	all := cat.All()
	if len(all) != agent.MaxCustomAgents+2 {
		t.Errorf("All() has %d agents, want %d", len(all), agent.MaxCustomAgents+2)
	}
	userIdx := slices.IndexFunc(all, func(a agent.CustomAgent) bool { return a.Name == "agent-000" && a.Source == agent.AgentSourceUser })
	projIdx := slices.IndexFunc(all, func(a agent.CustomAgent) bool { return a.Name == "agent-000" && a.Source == agent.AgentSourceProject })
	if userIdx < 0 || projIdx < 0 || userIdx > projIdx {
		t.Errorf("All() lists agent-000 at user=%d project=%d, want the user definition first", userIdx, projIdx)
	}
	if def, ok := cat.Lookup("agent-000"); !ok || def.Source != agent.AgentSourceUser {
		t.Errorf("Lookup(agent-000) = (%q, %v), want the user definition", def.Source, ok)
	}
	if def, ok := cat.Lookup("agent-zzz"); !ok || def.Source != agent.AgentSourceProject {
		t.Errorf("Lookup(agent-zzz) = (%q, %v), want the omitted project agent still found", def.Source, ok)
	}
	notices := strings.Join(cat.Notices(), "\n")
	want := fmt.Sprintf("1 custom agent(s) omitted from task tool spec (limit %d agents, %d KiB): agent-zzz", agent.MaxCustomAgents, agent.MaxCustomAgentsSpecBytes>>10)
	if !strings.Contains(notices, want) {
		t.Errorf("notices = %q, want it to contain %q", notices, want)
	}
}

// The task tool spec also caps the total description bytes; the agents that no
// longer fit are omitted in sorted order with a notice naming them.
func TestCustomAgentsActiveSpecByteCap(t *testing.T) {
	t.Parallel()

	ws := newAgentWorkspace(t)
	dir := filepath.Join(ws.HomeDir, "agents")
	desc := strings.Repeat("d", agent.MaxCustomAgentDescRunes)
	const total = 60
	for i := range total {
		name := fmt.Sprintf("bulky-agent-with-a-fairly-long-name-%03d", i)
		writeAgentFile(t, dir, name+".md", "---\nname: "+name+"\ndescription: "+desc+"\n---\nBody.\n")
	}
	cat := loadAgentCatalog(t, agent.CustomAgentsOptions{Workspace: ws, WorkspaceRoot: mustOpenRoot(t, ws.WorktreeRoot)})
	names := agentNames(cat.Active())
	// Each spec line costs 5 bytes of framing, the 39-byte name and the
	// 240-byte description: 57 * 284 bytes fit the 16 KiB budget, 58 do not.
	if len(names) != 57 {
		t.Fatalf("Active() has %d agents, want the 57 that fit the %d-byte spec cap", len(names), agent.MaxCustomAgentsSpecBytes)
	}
	if !slices.IsSorted(names) {
		t.Errorf("Active() names are not sorted: %v", names)
	}
	omitted := make([]string, 0, total-len(names))
	for i := len(names); i < total; i++ {
		omitted = append(omitted, fmt.Sprintf("bulky-agent-with-a-fairly-long-name-%03d", i))
	}
	want := fmt.Sprintf("%d custom agent(s) omitted from task tool spec (limit %d agents, %d KiB): %s",
		len(omitted), agent.MaxCustomAgents, agent.MaxCustomAgentsSpecBytes>>10, strings.Join(omitted, ", "))
	notices := strings.Join(cat.Notices(), "\n")
	if !strings.Contains(notices, want) {
		t.Errorf("notices = %q, want it to contain %q", notices, want)
	}
}
