package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestAddedDirs(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		"home/.kode/projects", "home/.ssh", "home/.config/gh", "home/lib/sub/deep", "home/other", "home/repo/pkg", "home/x/.git/hooks", "kode-home/sub", "far",
	} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "home", "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for at, target := range map[string]string{"home/to-lib": "lib", "home/repo/to-far": "../../far", "home/to-ssh": ".ssh", "home/to-home": "."} {
		if err := os.Symlink(target, filepath.Join(base, at)); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(base, "home")
	ws := config.WorkspacePaths{
		UserHomeDir: home, HomeDir: filepath.Join(base, "kode-home"), CWD: filepath.Join(home, "repo", "pkg"), WorktreeRoot: filepath.Join(home, "repo"),
	}
	in := func(names ...string) (dirs []string) {
		for _, name := range names {
			dirs = append(dirs, filepath.Join(base, name))
		}
		return dirs
	}
	for _, tc := range []struct {
		dirs []string // BASE stands for the parent of the home directory
		want []string
		err  string // in the refusal
	}{
		{[]string{"~/lib", "BASE/far"}, in("far", "home/lib"), ""},
		{[]string{"../../lib"}, in("home/lib"), ""}, // from the working directory
		{[]string{"~/to-lib", "BASE/home/lib/", "~/lib/sub/deep", "~/lib/sub"}, in("home/lib"), ""},
		{[]string{"~/lib/sub", "~/lib/sub/deep"}, in("home/lib/sub"), ""},
		{[]string{".", "~/repo", "~/repo/pkg"}, nil, ""}, // there already
		{[]string{"../to-far"}, in("far"), ""},

		{[]string{"~"}, nil, "holds the workspace"},
		{[]string{"/"}, nil, "holds the workspace"},
		{[]string{"~/to-home"}, nil, "holds the workspace"},
		{[]string{"~/.ssh"}, nil, "may not read"},
		{[]string{"~/to-ssh"}, nil, "may not read"},
		{[]string{"~/.kode/projects"}, nil, "may not read"},
		{[]string{"BASE/kode-home/sub"}, nil, "may not read"},
		{[]string{"~/.config"}, nil, "may not read"}, // holds the token of gh
		{[]string{"~/x/.git/hooks"}, nil, "git's own data"},
		{[]string{"~/file"}, nil, "not a directory"},
		{[]string{"~/lib", "~/gone"}, nil, "there is no such directory"},
		{[]string{" "}, nil, "must not be empty"},
	} {
		dirs := slices.Clone(tc.dirs)
		for i := range dirs {
			dirs[i] = strings.Replace(dirs[i], "BASE", base, 1)
		}
		got, _, err := addedDirs(ws, dirs, nil)
		if tc.err == "" && (err != nil || !slices.Equal(got, tc.want)) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("--add-dir %q = %q, %v; want %q %s", tc.dirs, got, err, tc.want, tc.err)
		}
	}

	// Nor can a project elsewhere take the home in: its keys would be files of the workspace.
	elsewhere := ws
	elsewhere.WorktreeRoot, elsewhere.CWD, elsewhere.ProjectRoot = filepath.Join(base, "far"), filepath.Join(base, "far"), ""
	if got, _, err := addedDirs(elsewhere, []string{"~"}, nil); err == nil || !strings.Contains(err.Error(), "may not read") {
		t.Errorf("the home beside a project: %q, %v", got, err)
	}

	// In a worktree elsewhere the checkout it belongs to is no less the workspace.
	away := ws
	away.WorktreeRoot, away.CWD, away.ProjectRoot = filepath.Join(base, "far"), filepath.Join(base, "far"), ws.WorktreeRoot
	if got, _, err := addedDirs(away, in("home"), nil); err == nil || !strings.Contains(err.Error(), "holds the checkout") {
		t.Errorf("above the checkout: %q, %v", got, err)
	}

	// The config is there for every project, so it stops none.
	got, notices, err := addedDirs(ws, []string{"~/lib"}, []string{"~/other", "~/gone", "../../lib", "~", "~/lib/sub"})
	if err != nil || !slices.Equal(got, in("home/lib", "home/other")) || len(notices) != 3 {
		t.Errorf("from the config: %q, %q, %v", got, notices, err)
	}
}

// A command can swap what an added directory holds for a link, so the sandbox of
// a task worktree is given no git metadata by a path in there.
func TestGitWritePathsLeaveOutAddedDirectories(t *testing.T) {
	t.Parallel()

	wt := taskWorktree{common: "/src/repo/.git", gitDir: "/src/repo/.git/worktrees/x"}
	for added, want := range map[string]int{"/src/repo": 0, "/src/repo/.git/objects": 3, "/src/repo2": 4, "": 4} {
		if got := wt.gitWritePaths(strings.Fields(added)); len(got) != want {
			t.Errorf("with %q added: %q, want %d paths", added, got, want)
		}
	}
}

// The directory reaches the model, its tools and its rules, and only this
// session: a resumed one is told what is added now.
func TestPrintWithAnAddedDirectory(t *testing.T) {
	t.Parallel()

	var lib string
	var requests []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests = append(requests, body)
		delta := `{"content":"done"}`
		if strings.Contains(string(body["messages"]), "please edit") && !strings.Contains(string(body["messages"]), `"role":"tool"`) {
			args, _ := json.Marshal(fmt.Sprintf(`{"path":%q,"content":"new"}`, filepath.Join(lib, "f")))
			delta = `{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"write_file","arguments":` + string(args) + `}}]}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\ndata: [DONE]\n\n", delta)
	}))
	defer srv.Close()
	env := &printEnv{}
	env.homeDir, env.repoDir = newTUITestRepo(t, srv.URL, "")
	lib = filepath.Join(filepath.Dir(env.repoDir), "lib")
	if err := os.Mkdir(lib, 0o700); err != nil {
		t.Fatal(err)
	}
	lib, err := filepath.EvalSymlinks(lib)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args  []string
		named bool
		file  string
	}{
		{[]string{"--permission-mode", "acceptEdits", "-p", "please edit"}, false, ""},
		{[]string{"--add-dir", lib, "-p", "please edit"}, true, ""}, // nobody can agree to it
		{[]string{"--add-dir", "../lib", "--permission-mode", "acceptEdits", "-p", "please edit"}, true, "new"},
		{[]string{"--resume", "latest", "-p", "again"}, false, "new"},
		{[]string{"--resume", "latest", "--add-dir", lib, "-p", "again"}, true, "new"},
	} {
		requests = nil
		if run := env.run(t, strings.NewReader(""), tc.args...); run.err != nil {
			t.Fatalf("%q: %v", tc.args, run.err)
		}
		system := printRun{requests: requests}.systemMessage(t, 0)
		if named := strings.Contains(system, "The user added these directories to it: "+lib+"."); named != tc.named {
			t.Errorf("%q: the system message names the directory: %v", tc.args, named)
		}
		if got, _ := os.ReadFile(filepath.Join(lib, "f")); string(got) != tc.file {
			t.Errorf("%q: the file holds %q, want %q", tc.args, got, tc.file)
		}
	}

	if _, err := newApp(cliOptions{HomeDir: env.homeDir, CWD: env.repoDir, AddDirs: []string{"nowhere"}}); err == nil || !strings.Contains(err.Error(), "--add-dir nowhere") {
		t.Errorf("a directory that does not exist: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.repoDir, ".kode.yaml"), []byte("permissions:\n  add_dirs: [/]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newApp(cliOptions{HomeDir: env.homeDir, CWD: env.repoDir}); err == nil || !strings.Contains(err.Error(), "add_dirs") {
		t.Errorf("a repository added a directory: %v", err)
	}
}
