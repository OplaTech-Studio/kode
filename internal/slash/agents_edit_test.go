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
)

// agentEditCase scripts one thing $EDITOR can do to a sub-agent file and what
// /agents edit then reports about it.
type agentEditCase struct {
	name    string
	edit    func(t *testing.T, path string) (bool, string, error)
	wantOut []string
	wantErr string
}

var agentEditCases = []agentEditCase{
	{
		name:    "editor saved the file",
		edit:    func(*testing.T, string) (bool, string, error) { return true, "", nil },
		wantOut: []string{"edited ~/.kode/agents/mine.md (saved ~/.kode/agents/mine.md)", "[info] new or edited sub-agents"},
	},
	{
		name: "editor failed",
		edit: func(*testing.T, string) (bool, string, error) {
			return false, "", errors.New("editor exited 1")
		},
		wantErr: "editor failed: editor exited 1",
	},
	{
		name: "editor left unparsable frontmatter",
		edit: func(t *testing.T, path string) (bool, string, error) {
			writeAgentFile(t, path, "no frontmatter at all\n")
			return true, "", nil
		},
		wantOut: []string{"[warn] validation error in ~/.kode/agents/mine.md", "fix with /agents edit mine"},
	},
	{
		name: "editor wrote values the cap and the mode forbid",
		edit: func(t *testing.T, path string) (bool, string, error) {
			writeAgentFile(t, path, agentDoc("mine", "max_steps: 999\nread_only: true\ntools:\n  - bash\n"))
			return true, "", nil
		},
		wantOut: []string{
			"[warn] max_steps 999 capped to 200",
			"[warn] ignored disallowed tools in allowlist: bash",
			"[info] new or edited sub-agents",
		},
	},
	{
		name: "editor deleted the file",
		edit: func(t *testing.T, path string) (bool, string, error) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return true, "", nil
		},
		wantOut: []string{"[warn] validation failed:"},
	},
	{
		name: "editor emptied the file",
		edit: func(t *testing.T, path string) (bool, string, error) {
			writeAgentFile(t, path, "")
			return true, "", nil
		},
		wantOut: []string{"[warn] validation failed: agent definition size 0 outside (0, 1048576]"},
	},
	{
		name: "editor wrote more than 1 MiB",
		edit: func(t *testing.T, path string) (bool, string, error) {
			writeAgentFile(t, path, agentDoc("mine", "")+strings.Repeat("x", agent.MaxCustomAgentFileBytes))
			return true, "", nil
		},
		wantOut: []string{"[warn] validation failed: agent definition size", "outside (0, 1048576]"},
	},
	{
		name: "editor replaced the file with a directory",
		edit: func(t *testing.T, path string) (bool, string, error) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return true, "", nil
		},
		wantOut: []string{"[warn] validation failed: agent definition must be a regular file"},
	},
}

func TestSlashAgentsEditorFeedback(t *testing.T) {
	t.Parallel()

	for _, tc := range agentEditCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			editFn := func(_ context.Context, path string) (bool, string, error) {
				return tc.edit(t, path)
			}
			ws, _, router := newAgentsSlashFixture(t, nil, nil, editFn)
			userDir, _ := agentHome(ws)
			writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))

			if tc.wantErr != "" {
				wantAgentsError(t, router, "/agents edit mine", tc.wantErr)
				return
			}
			wantAgentsOutput(t, router, "/agents edit mine", tc.wantOut...)
		})
	}
}

func TestSlashAgentsEditPicksTheRightScope(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
	userDir, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
	writeAgentFile(t, filepath.Join(projectDir, "theirs.md"), agentDoc("theirs", ""))

	// A user agent is edited in the kode home, a project agent in the
	// repository, without having to pass --project for either.
	wantAgentsOutput(t, router, "/agents edit mine", "edited ~/.kode/agents/mine.md")
	wantAgentsOutput(t, router, "/agents edit theirs",
		"edited ", ".kode/agents/theirs.md ($EDITOR is not set",
		"[info] project agents in .kode/agents require explicit approval")

	wantAgentsError(t, router, "/agents edit ghost",
		"no agent file at ~/.kode/agents/ghost.md", "/agents create ghost creates one")
	// What an error names is about the same file: without --project one of the user comes first.
	wantAgentsError(t, router, "/agents edit mine --project",
		".kode/agents/mine.md", "/agents create mine --project creates one")
	wantAgentsError(t, router, "/agents create theirs --project",
		"already exists at ", "use /agents edit theirs --project")

	// A name the catalog would never accept never reaches the filesystem.
	for bad, want := range map[string]string{
		"../escape": "invalid agent name",
		"Bad":       "invalid agent name",
		"task":      "collides with a built-in kode agent",
	} {
		wantAgentsError(t, router, "/agents edit "+bad, want)
	}
}

func TestSlashAgentsEditRefusesASymlinkedProjectDir(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
	_, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(projectDir, "theirs.md"), agentDoc("theirs", ""))
	if err := os.RemoveAll(projectDir); err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(ws.WorktreeRoot, ".kode", "real-agents")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, projectDir); err != nil {
		t.Fatal(err)
	}

	wantAgentsError(t, router, "/agents edit theirs --project", "refusing to follow symlink directory")
}

func TestSlashAgentsEditWithoutKodeHomeUsesTheProjectCopy(t *testing.T) {
	t.Parallel()

	ws, _, router := newAgentsSlashFixture(t, nil, nil, nil, func(o *slash.Options) {
		o.Workspace.HomeDir = ""
	})
	_, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(projectDir, "proj-bot.md"), agentDoc("proj-bot", ""))

	wantAgentsOutput(t, router, "/agents edit proj-bot",
		"edited ", ".kode/agents/proj-bot.md ($EDITOR is not set")
}

// createRefusalSetup puts the agents directories into a state a user can get
// them into, keyed by the case that names it.
var createRefusalSetup = map[string]func(t *testing.T, ws config.WorkspacePaths){
	".kode is a file": func(t *testing.T, ws config.WorkspacePaths) {
		if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, ".kode"), []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
	},
	".kode is a symlink inside the worktree": func(t *testing.T, ws config.WorkspacePaths) {
		realKode := filepath.Join(ws.WorktreeRoot, "real-kode")
		if err := os.MkdirAll(realKode, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realKode, filepath.Join(ws.WorktreeRoot, ".kode")); err != nil {
			t.Fatal(err)
		}
	},
	"the user agents dir is a file": func(t *testing.T, ws config.WorkspacePaths) {
		if err := os.WriteFile(filepath.Join(ws.HomeDir, "agents"), []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
	},
	"the kode home is a file": func(t *testing.T, ws config.WorkspacePaths) {
		if err := os.Remove(ws.HomeDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ws.HomeDir, []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
	},
	"the kode home is not writable": func(t *testing.T, ws config.WorkspacePaths) {
		lockDir(t, ws.HomeDir, 0o500)
	},
	"the kode home cannot be searched": func(t *testing.T, ws config.WorkspacePaths) {
		lockDir(t, ws.HomeDir, 0o000)
	},
	"the agents dir cannot be searched": func(t *testing.T, ws config.WorkspacePaths) {
		lockDir(t, makeAgentsDir(t, ws), 0o000)
	},
	"the agents dir cannot be read": func(t *testing.T, ws config.WorkspacePaths) {
		lockDir(t, makeAgentsDir(t, ws), 0o100)
	},
	"the agents dir is not writable": func(t *testing.T, ws config.WorkspacePaths) {
		lockDir(t, makeAgentsDir(t, ws), 0o500)
	},
	"the kode home sits inside the git metadata": func(t *testing.T, ws config.WorkspacePaths) {
		if err := os.MkdirAll(filepath.Join(ws.WorktreeRoot, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	},
}

// makeAgentsDir creates ~/.kode/agents and returns it.
func makeAgentsDir(t *testing.T, ws config.WorkspacePaths) string {
	t.Helper()
	userDir, _ := agentHome(ws)
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return userDir
}

// lockDir takes permissions away from dir until the test ends.
func lockDir(t *testing.T, dir string, perm os.FileMode) {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	restore := info.Mode().Perm()
	if err := os.Chmod(dir, perm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, restore) })
}

func TestSlashAgentsCreateRefusesUnsafeTargets(t *testing.T) {
	t.Parallel()

	insideGit := func(o *slash.Options) {
		o.Workspace.HomeDir = filepath.Join(o.Workspace.WorktreeRoot, ".git", "kode-home")
	}
	gone := func(o *slash.Options) {
		o.Workspace.WorktreeRoot = filepath.Join(o.Workspace.UserHomeDir, "gone")
	}
	noRoot := func(o *slash.Options) { o.Workspace.WorktreeRoot = "" }

	cases := []struct {
		name    string
		line    string
		tweak   func(*slash.Options)
		wantErr []string
	}{
		{name: ".kode is a file", line: "/agents create new-bot --project",
			wantErr: []string{"refusing project agent path .kode/agents", "not a directory"}},
		{name: ".kode is a symlink inside the worktree", line: "/agents create new-bot --project",
			wantErr: []string{"project .kode dir: refusing to follow symlink directory"}},
		{name: "the user agents dir is a file", line: "/agents create new-bot",
			wantErr: []string{"user agents dir", "not a directory"}},
		{name: "the kode home is a file", line: "/agents create new-bot",
			wantErr: []string{"kode home", "not a directory"}},
		{name: "the kode home is not writable", line: "/agents create new-bot",
			wantErr: []string{"user agents dir", "permission denied"}},
		{name: "the kode home cannot be searched", line: "/agents create new-bot",
			wantErr: []string{"user agents dir", "permission denied"}},
		{name: "the agents dir cannot be searched", line: "/agents create new-bot",
			wantErr: []string{"stat ~/.kode/agents/new-bot.md", "permission denied"}},
		{name: "the agents dir cannot be read", line: "/agents create new-bot",
			wantErr: []string{"open agents directory ~/.kode/agents", "permission denied"}},
		{name: "the agents dir is not writable", line: "/agents create new-bot",
			wantErr: []string{"create agent file ~/.kode/agents/new-bot.md", "permission denied"}},
		{name: "the kode home sits inside the git metadata", line: "/agents create new-bot", tweak: insideGit,
			wantErr: []string{"user agents directory resolves into git metadata"}},
		{name: "project scope without a worktree root", line: "/agents create new-bot --project", tweak: noRoot,
			wantErr: []string{"workspace worktree root is not configured"}},
		{name: "project scope with a worktree root that is gone", line: "/agents create new-bot --project", tweak: gone,
			wantErr: []string{"stat worktree"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws, _, router := newAgentsSlashFixture(t, nil, nil, nil, tc.tweak)
			if setup := createRefusalSetup[tc.name]; setup != nil {
				setup(t, ws)
			}
			wantAgentsError(t, router, tc.line, tc.wantErr...)
		})
	}
}

func TestSlashAgentsEditOnAnUnreadableAgentsDir(t *testing.T) {
	t.Parallel()

	t.Run("a file that cannot be stat'd", func(t *testing.T) {
		t.Parallel()
		ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
		userDir, _ := agentHome(ws)
		writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
		lockDir(t, userDir, 0o000)
		wantAgentsError(t, router, "/agents edit mine", "stat ~/.kode/agents/mine.md")
	})

	t.Run("a directory that cannot be opened", func(t *testing.T) {
		t.Parallel()
		ws, _, router := newAgentsSlashFixture(t, nil, nil, nil)
		userDir, _ := agentHome(ws)
		writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
		lockDir(t, userDir, 0o100)
		wantAgentsError(t, router, "/agents edit mine", "open agents directory ~/.kode/agents")
	})
}
