package slash_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestCwdShowsDirectoryGitAndProject(t *testing.T) {
	t.Parallel()
	repoGit := func(context.Context) (slash.GitStatus, bool, error) {
		return slash.GitStatus{Branch: "main", Changed: 2}, true, nil
	}
	noRepo := func(context.Context) (slash.GitStatus, bool, error) { return slash.GitStatus{}, false, nil }
	syncCfg := config.Config{Remote: config.RemoteConfig{Mode: "sync"}}
	trusted := &fakeTrust{t: slash.RemoteTrust{Key: "example.invalid/demo/mux-memory", Trusted: true}}

	cases := []struct {
		name string
		opts slash.Options
		want string
	}{
		{
			name: "repository with memory sync",
			opts: slash.Options{
				Workspace:   config.WorkspacePaths{UserHomeDir: "/home/u", CWD: "/home/u/proj", WorktreeRoot: "/home/u/proj", RepoID: "proj-1a2b"},
				GitStatus:   repoGit,
				Config:      syncCfg,
				MemoryKey:   func(context.Context) string { return "example.invalid/demo/mux-memory" },
				RemoteTrust: trusted,
			},
			want: "cwd       ~/proj\ngit       main · 2 changed files\nproject   proj-1a2b · memory: example.invalid/demo/mux-memory (trusted)",
		},
		{
			name: "launched from a subdirectory",
			opts: slash.Options{
				Workspace: config.WorkspacePaths{UserHomeDir: "/home/u", CWD: "/home/u/proj/web", WorktreeRoot: "/home/u/proj", RepoID: "proj-1a2b"},
				GitStatus: repoGit,
			},
			want: "cwd       ~/proj/web\nworktree  ~/proj\ngit       main · 2 changed files\nproject   proj-1a2b · memory: local only",
		},
		{
			name: "not a repository",
			opts: slash.Options{
				Workspace:   config.WorkspacePaths{UserHomeDir: "/home/u", CWD: "/tmp/notes", WorktreeRoot: "/tmp/notes", RepoID: "notes-9f"},
				GitStatus:   noRepo,
				Config:      syncCfg,
				MemoryKey:   func(context.Context) string { return "" },
				RemoteTrust: trusted,
			},
			want: "cwd       /tmp/notes\nproject   notes-9f · memory: sync (no remote_repo_key)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := slash.NewRouter(tc.opts).Dispatch(context.Background(), "/cwd")
			if err != nil || res.Output != tc.want {
				t.Fatalf("/cwd = (%q, %v), want\n%s", res.Output, err, tc.want)
			}
		})
	}
}

func TestCwdCopyPutsTheAbsolutePathOnTheClipboard(t *testing.T) {
	t.Parallel()
	var copied []string
	ws := config.WorkspacePaths{UserHomeDir: "/home/u", CWD: "/home/u/proj"}
	sr := slash.NewRouter(slash.Options{Workspace: ws, CopyText: func(s string) (bool, error) {
		copied = append(copied, s)
		return true, nil
	}})
	res, err := sr.Dispatch(context.Background(), "/cwd copy")
	if err != nil || res.Output != "copied /home/u/proj" || len(copied) != 1 || copied[0] != "/home/u/proj" {
		t.Fatalf("/cwd copy = (%q, %v), copied %q", res.Output, err, copied)
	}

	failing := slash.NewRouter(slash.Options{Workspace: ws, CopyText: func(string) (bool, error) { return false, errors.New("no clipboard") }})
	if _, err := failing.Dispatch(context.Background(), "/cwd copy"); err == nil {
		t.Fatal("a failed copy must be reported")
	}
	if _, err := slash.NewRouter(slash.Options{Workspace: ws}).Dispatch(context.Background(), "/cwd copy"); err == nil {
		t.Fatal("copy without a terminal must say so")
	}
}

func TestHelpAndShortcutsListPermissionsAndCwd(t *testing.T) {
	t.Parallel()
	res, err := slash.NewRouter(slash.Options{}).Dispatch(context.Background(), "/help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/permissions", "/cwd", "show the working directory, git branch and project", "/permissions for rules"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/help missing %q:\n%s", want, res.Output)
		}
	}
	if !slices.ContainsFunc(ui.HelpKeys, func(k ui.HelpKey) bool { return strings.Contains(k.Does, "/permissions") }) {
		t.Error("the ? shortcuts must point at /permissions")
	}
}
