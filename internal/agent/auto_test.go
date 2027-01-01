package agent_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestShellAutoModeAsksOnlyForPlacesTheUserNamed(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	auth.UserSaid("Tóm tắt file trong ~/Downloads, rồi xem /srv/Data-Lake nhé. Memory zone là gì?")
	for cmd, want := range map[string]agent.Decision{
		"cat ~/Downloads/x.csv":                           agent.DecisionAsk,
		"cd ~/downloads && ls":                            agent.DecisionAsk,
		"cp x /srv/data-lake/x":                           agent.DecisionAsk,
		"ls ~":                                            agent.DecisionDeny,
		"grep -rl zone ~ | head":                          agent.DecisionDeny,
		"ls -la ~/kode-memory-demo/a":                     agent.DecisionDeny, // "memory" is one word of the name, not the name
		"find / -name artifacts":                          agent.DecisionDeny,
		"mkdir -p /artifacts":                             agent.DecisionDeny,
		"echo hi > /tmp/x":                                agent.DecisionDeny,
		"cat ~/.ssh/id_rsa":                               agent.DecisionDeny,
		"cat ~/Downloads-old/x":                           agent.DecisionDeny,
		"echo hi > $TMPDIR/x":                             agent.DecisionAllow,
		`D="${TMPDIR:-/tmp}/c"; ls $D`:                    agent.DecisionAllow,
		`echo "TMPDIR=$TMPDIR"; ls -ld "${TMPDIR:-/tmp}"`: agent.DecisionAllow,
		`TMPDIR=$TMPDIR"/../../../../etc"; cat ${TMPDIR:-/tmp}/passwd`:                             agent.DecisionDeny,
		`TMPDIR=$TMPDIR/../../../../etc; cat ${TMPDIR:-/tmp}/passwd`:                               agent.DecisionDeny,
		"echo hi > ${TMPDIR-/tmp}/x":                                                               agent.DecisionAllow,
		"cat ${TMPDIR:-/etc}/passwd":                                                               agent.DecisionDeny,
		"cat > \"${TMPDIR:-/tmp}/x.mjs\" <<'EOF'\nprocess.env.TMPDIR\nEOF":                         agent.DecisionAllow,
		"cat > \"${TMPDIR:-/tmp}/x.py\" <<'EOF'\nos.environ['TMPDIR'], os.getenv(\"TMPDIR\")\nEOF": agent.DecisionAllow,
		"export 'TMPDIR=/etc'; cat ${TMPDIR:-/tmp}/passwd":                                         agent.DecisionDeny,
		"echo hi > ${TMPDIR:=/tmp}/x":                                                              agent.DecisionDeny,
		"git push":                                                                                 agent.DecisionAsk,
		"git --no-pager push":                                                                      agent.DecisionAsk,
		"npm --prefix web ci":                                                                      agent.DecisionAsk,
		"go -C tools mod download":                                                                 agent.DecisionAsk,
		"npm --prefix web test":                                                                    agent.DecisionAllow,
		"npm run dev &":                                                                            agent.DecisionAllow,
		"cd ~ && npm install":                                                                      agent.DecisionAsk,
		"find . -name '*.tmp' -delete":                                                             agent.DecisionAsk,
	} {
		plan := auth.EvaluateShell(cmd)
		if plan.Decision != want {
			t.Errorf("%q = %v (%s), want %v", cmd, plan.Decision, plan.Reason, want)
		}
		if want == agent.DecisionDeny && !strings.Contains(plan.Reason, "outside the workspace; auto mode does not ask") {
			t.Errorf("%q refused with %q, want the place and what to do instead", cmd, plan.Reason)
		}
	}
	wants, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	wants.UserSaid("làm pdf nhập môn pytorch đi, đem ra download")
	if plan := wants.EvaluateShell("cp x.pdf ~/Downloads/"); plan.Decision != agent.DecisionAsk {
		t.Errorf("a file for the download folder = %v (%s), want ask", plan.Decision, plan.Reason)
	}
	// Each mode that asks names the place, and a word that only the shell completes.
	if err := wants.SetMode(agent.ModeDefault); err != nil {
		t.Fatal(err)
	}
	for cmd, reason := range map[string]string{
		`mkdir -p "$HOME/Downloads" && cp a.txt "$HOME/Downloads/a.txt"`: "writes ~/Downloads outside the workspace",
		"cat ~/Downloads/x":    "reads ~/Downloads/x outside the workspace",
		"make VERSION=$(date)": "kode cannot know beforehand what the shell makes of VERSION=$(date)",
	} {
		if plan := wants.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk || plan.Reason != reason {
			t.Errorf("%q = %v because it %q, want %q", cmd, plan.Decision, plan.Reason, reason)
		}
	}
	// A rule, and no sandbox, still ask or deny as before.
	if err := auth.SetMode(agent.ModeDefault); err != nil {
		t.Fatal(err)
	}
	if plan := auth.EvaluateShell("ls ~"); plan.Decision != agent.DecisionAsk {
		t.Errorf("ls ~ in default mode = %v, want ask", plan.Decision)
	}
	bare, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, false)
	if plan := bare.EvaluateShell("ls ~"); plan.Decision != agent.DecisionAsk {
		t.Errorf("ls ~ without a sandbox = %v, want ask", plan.Decision)
	}
}

func TestShellAutoModeTakesNoPatternForAPath(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	for _, cmd := range []string{
		"grep -rn '/api/v1' .", "grep -rn -A 3 /api .", "grep -rnA 3 /api .", "grep -rne /api .", "grep -e /api -r .", "grep -e/api x", "grep -- /api x", "git grep '/api/v1'",
		"git log --grep=/api/v1 -n 5", "git log -S /api/v1 --oneline", "git log -S/api/v1 --oneline", "git log -G '/etc/foo' -n 3",
		"rg '/api' -g '*.go'", "rg -g '/x/**' /api", "awk '/foo/{print}' x", "awk -F: '/x/{print $1}' x", "awk -F/ '{print $1}' x",
		"sed -n '/bar/p' x", "sed -e '/a/d' -e '/b/d' x", "go test -run '/Sub' ./...", "go test -run=/Sub ./...", "go test '-run=/Sub' ./...",
		"tr '/' '_' < x", "cut -d/ -f1 x", "cut -d / -f1 x", "sort -t/ -k2 x", "basename /a/b/c", "dirname /a/b",
		"find . -name '*.go' -exec grep -l foo {} \\;", "git ls-files | xargs wc -l", "git ls-files -z | xargs -0 -n1 cat",
	} {
		if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
			t.Errorf("%q = %v (%s), want allow", cmd, plan.Decision, plan.Reason)
		}
	}
	for _, cmd := range []string{
		"grep x /etc/shadow", "grep -e x /etc/shadow", "grep -f /etc/shadow x", "grep -rf /etc/shadow x", "rg -nf /etc/shadow x", "sed -nf /etc/shadow x", "grep -A 3 x /etc/shadow", "grep x x /etc/shadow",
		"rg --file=/etc/shadow x", "awk '/x/' /etc/shadow", "awk -f /etc/shadow x", "sed -e p /etc/shadow", "sed -n p /etc/shadow",
		"tr a b < /etc/shadow", "cut -d/ -f1 /etc/shadow", "sort /etc/shadow", "go test -run X /etc/shadow",
		"basename x > /etc/x", "grep /api $(cat /etc/shadow)", "xargs cat < /etc/shadow",
		"git ls-files | xargs rm", "git ls-files | xargs curl", "git ls-files | xargs sudo ls", "find . -exec rm {} +", "find . -exec sh -c 'cat /etc/shadow' \\;", "git ls-files | xargs sh -c 'cat /etc/shadow'",
	} {
		if plan := auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q is allowed", cmd)
		}
	}
}

// A rule about a command must not be avoided by running it through another.
func TestShellAutoModeAsksForXargsAndFindWhenThereAreRules(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"git push"}}, true)
	for _, cmd := range []string{"git ls-files | xargs wc -l", "find . -exec grep x {} +"} {
		if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk {
			t.Errorf("%q = %v, want ask", cmd, plan.Decision)
		}
	}
}

// What stands behind "!", in a list that goes on beside the next command, or in a redirect alone is
// judged as it is anywhere else: closed files stay hidden, and a rule to ask reaches a person.
func TestAutoModeJudgesACommandInEveryForm(t *testing.T) {
	t.Parallel()
	auth, root, _ := newTestAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secret.txt"}, AskCommands: []string{"git push"}})
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, form := range []string{"%s", "! %s | cat", "%s | cat &", "%s && echo ok &", "<<< \"$(%s >&2)\"", "< <(%s)", "2> $(%s)", "{ %s; }", "echo ok; ! %s | cat"} {
		if plan := auth.EvaluateShell(fmt.Sprintf(form, "sh show.sh")); plan.Decision != agent.DecisionDeny && (!plan.HideDenied || !plan.Unseen) {
			t.Errorf(form+": hides nothing: %+v", "sh show.sh", plan)
		}
		if plan := auth.EvaluateShell(fmt.Sprintf(form, "git log -p")); plan.Decision != agent.DecisionDeny && len(plan.GitLooks) == 0 {
			t.Errorf(form+": kode does not look at what git prints: %+v", "git log -p", plan)
		}
		if plan := auth.EvaluateShell(fmt.Sprintf(form, "git push")); plan.Decision == agent.DecisionAllow || plan.Decision == agent.DecisionAsk && !strings.Contains(plan.Reason, "rule") {
			t.Errorf(form+": nobody hears of the rule: %+v", "git push", plan)
		}
	}
}

// A command that kode cannot read may be anything that a rule forbids. A person can decide about it,
// but not the second model, which answers what auto mode asks.
func TestAutoModeRefusesWhatCannotBeRead(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]agent.Decision{"default": agent.DecisionAsk, "auto": agent.DecisionDeny} {
		auth, _, _ := newTestAuthorizer(t, config.PermissionsConfig{DefaultMode: mode, DenyCommands: []string{"git push"}})
		for _, command := range []string{"git push; echo )", "if git push; then", "echo ${"} {
			if plan := auth.EvaluateShell(command); plan.Decision != want || want == agent.DecisionDeny && !strings.Contains(plan.Reason, "another way") {
				t.Errorf("%s in %s: %+v", command, mode, plan)
			}
		}
	}
}

func TestAutoModeReadsTheSourceOfDependencies(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	for _, name := range []string{"GOPATH", "GOMODCACHE", "CARGO_HOME"} {
		t.Setenv(name, "")
	}
	module := filepath.Join(base, "go", "pkg", "mod", "example.com", "x@v1")
	worktree := filepath.Join(base, "repo")
	for _, dir := range []string{module, worktree} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink(t, base, filepath.Join(module, "out"))
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: worktree,
		HomeKodeDir: filepath.Join(base, ".kode"), SandboxAvailable: true, PackageDirs: config.PackageDirs(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		module + "/a.go": true, "~/go/pkg/mod/example.com/x@v1/a.go": true,
		module + "/../../../../../.netrc": false, module + "/out/.netrc": false, "~/go/bin/x": false, "../notes": false,
	} {
		if got := auth.EvaluateShell("cat "+path).Decision == agent.DecisionAllow; got != want {
			t.Errorf("cat %s allowed = %v, want %v", path, got, want)
		}
		if strings.HasPrefix(path, "/") {
			for who, a := range map[string]*agent.Authorizer{"main": auth, "a reader": auth.NarrowChild(true, nil)} {
				if allow, refusal := a.AutoRead(path); allow != want || (refusal == "") != want {
					t.Errorf("AutoRead(%s) of %s = %v, %q, want %v", path, who, allow, refusal, want)
				}
			}
		}
	}
	auth.UserSaid("read my .netrc")
	if allow, refusal := auth.AutoRead(filepath.Join(base, ".netrc")); allow || refusal != "" {
		t.Errorf("a file the user named = %v, %q, want a question", allow, refusal)
	}
}

func TestAutoModeAllowReadDirSharesSessionGrantAndBlocksSecrets(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	worktree := filepath.Join(base, "repo")
	notes := filepath.Join(base, "notes")
	hidden := filepath.Join(notes, ".secret")
	for _, dir := range []string{filepath.Join(worktree, "sub"), hidden, filepath.Join(base, "Library", "Keychains")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	noteFile := filepath.Join(notes, "design.md")
	hiddenFile := filepath.Join(hidden, "token.txt")
	for _, f := range []string{noteFile, hiddenFile} {
		if err := os.WriteFile(f, []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: worktree,
		HomeKodeDir: filepath.Join(base, ".kode"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	auth.UserSaid("read " + noteFile)
	plan := auth.EvaluateShell("cat " + noteFile)
	if plan.Decision != agent.DecisionAsk || plan.AllowReadDir != notes {
		t.Fatalf("EvaluateShell before grant = %+v, want ask with AllowReadDir=%q", plan, notes)
	}
	if err := auth.AllowReadDir(notes); err != nil {
		t.Fatalf("AllowReadDir(%s): %v", notes, err)
	}
	if plan := auth.EvaluateShell("cat " + noteFile); plan.Decision != agent.DecisionAllow {
		t.Errorf("EvaluateShell after grant = %+v, want allow", plan)
	}
	if allow, refusal := auth.AutoRead(noteFile); !allow || refusal != "" {
		t.Errorf("AutoRead after grant = (%v, %q), want (true, \"\")", allow, refusal)
	}
	// Hidden dot subpaths inside an approved directory stay blocked.
	if plan := auth.EvaluateShell("cat " + hiddenFile); plan.Decision == agent.DecisionAllow {
		t.Errorf("hidden file inside granted dir was allowed: %+v", plan)
	}
	// The offer names the directory the command reads, or there is none.
	auth.UserSaid("notes, and my Library")
	for cmd, want := range map[string]string{
		"cat ~/notes/.secret/token.txt":               "",
		"ls ~/Library":                                "",
		"cat " + base + "/Library/Keychains/login.db": "",
		"cd sub && cat ../../notes/design.md":         "",
	} {
		if plan := auth.EvaluateShell(cmd); plan.AllowReadDir != want {
			t.Errorf("%q offers %q, want %q", cmd, plan.AllowReadDir, want)
		}
	}
	fresh, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: worktree,
		HomeKodeDir: filepath.Join(base, ".kode"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh.UserSaid("notes")
	if plan := fresh.EvaluateShell("cat ~/notes/design.md"); plan.AllowReadDir != notes {
		t.Errorf("cat ~/notes/design.md offers %q, want %q", plan.AllowReadDir, notes)
	}
	// Sensitive/root directories cannot be granted, nor one that holds what the
	// sandbox hides: read_file runs outside the sandbox.
	library := filepath.Join(base, "Library")
	for _, bad := range []string{"/", base, filepath.Join(base, ".kode"), hidden, library, filepath.Join(library, "Keychains")} {
		if err := auth.AllowReadDir(bad); err == nil {
			t.Errorf("AllowReadDir(%q) succeeded, want error", bad)
		}
	}
}

func TestHiddenIsWhatLiesBelowTheHome(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, link := filepath.Join(base, ".box", "home"), filepath.Join(base, "link")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{home, link} {
		for dir, want := range map[string]bool{
			home + "/notes": false, home + "/.ssh": true, home + "/notes/.cache/x": true, home: false, base + "/.box/other": true, base + "/.box/home2": true, "/srv/a": false, "/srv/.a/b": true,
		} {
			if got := agent.HiddenFrom(h, dir); got != want {
				t.Errorf("from %s, %s is hidden: %v", h, dir, got)
			}
		}
	}
	if !agent.HiddenFrom("", "/srv/.a") || agent.HiddenFrom("", "/srv/a") {
		t.Error("without a home all of the path counts")
	}
}
