package sandbox_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func TestDefaultPolicyProtectsSensitiveHomeDirectories(t *testing.T) {
	t.Parallel()

	ws := config.WorkspacePaths{
		UserHomeDir:   "/Users/alice",
		HomeDir:       "/Users/alice/.kode",
		WorktreeRoot:  "/Users/alice/proj",
		TmpDir:        "/Users/alice/.kode/projects/-Users-alice-proj/tmp/logs",
		SandboxTmpDir: "/Users/alice/.kode/projects/-Users-alice-proj/tmp/sandbox",
	}
	pol := sandbox.DefaultPolicy(ws, false)
	if pol.WorktreeRoot != ws.WorktreeRoot || pol.ProjectTmpDir != ws.SandboxTmpDir {
		t.Fatalf("unexpected roots: %+v", pol)
	}
	// kode's logs are readable so the model can grep them, but a sandboxed
	// command must not be able to plant files there.
	if !slices.Contains(pol.ReadOnlyPaths, ws.TmpDir) || pol.ProjectTmpDir == ws.TmpDir {
		t.Errorf("logs dir must be read-only and separate from the sandbox tmp dir: %+v", pol)
	}
	if pol.AllowNetwork {
		t.Errorf("expected AllowNetwork=false by default")
	}

	for _, secretDir := range []string{
		"/Users/alice/.kode",
		"/Users/alice/.ssh",
		"/Users/alice/.aws",
		"/Users/alice/.gnupg",
		"/Users/alice/.config/gh",
		"/Users/alice/.netrc",
		"/Users/alice/.git-credentials",
		"/Users/alice/.config/git/credentials",
		"/Users/alice/.password-store",
		"/Users/alice/.local/share/keyrings",
		"/Users/alice/.mozilla",
		"/Users/alice/.docker",
		"/Users/alice/.kube",
		"/Users/alice/.npmrc",
		"/Users/alice/.pypirc",
		"/Users/alice/.config/gcloud",
		"/Users/alice/.azure",
		"/Users/alice/Library/Keychains",
		"/Users/alice/.zsh_history",
		"/Users/alice/.bash_history",
		"/Users/alice/.local/share/fish/fish_history",
		"/Users/alice/.python_history",
		"/Users/alice/.node_repl_history",
		"/Users/alice/.psql_history",
		"/Users/alice/.mysql_history",
		"/Users/alice/.lesshst",
		"/Users/alice/.codex",
		"/Users/alice/.claude",
		"/Users/alice/.gemini",
		"/Users/alice/.cargo/credentials",
		"/Users/alice/.cargo/credentials.toml",
		"/Users/alice/.yarnrc",
		"/Users/alice/.yarnrc.yml",
		"/Users/alice/.gem/credentials",
		"/Users/alice/.m2/settings.xml",
		"/Users/alice/.terraform.d",
		"/Users/alice/.vault-token",
		"/Users/alice/.pgpass",
		"/Users/alice/.my.cnf",
		"/Users/alice/.config/op",
		"/Users/alice/Library/Application Support",
		"/Users/alice/Library/Cookies",
		"/Users/alice/Library/Mail",
		"/Users/alice/Library/Messages",
	} {
		if !slices.Contains(pol.DenyReadPaths, secretDir) {
			t.Errorf("DenyReadPaths missing %q in %v", secretDir, pol.DenyReadPaths)
		}
	}
}

func TestCanonicalPathResolvesSymlinkAncestorsForUncreatedChildren(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	linkDir := filepath.Join(base, "sym")
	targetDir := filepath.Join(base, "real")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Symlink(targetDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	uncreated := filepath.Join(linkDir, ".kode", "projects", "r1", "tmp")
	got, err := sandbox.CanonicalPath(uncreated)
	if err != nil {
		t.Fatalf("CanonicalPath: %v", err)
	}
	want := filepath.Join(realBase, "real", ".kode", "projects", "r1", "tmp")
	if got != want {
		t.Errorf("CanonicalPath = %q, want %q", got, want)
	}
}

func TestSeatbeltProfileEscapesQuotesAndRejectsControlCharacters(t *testing.T) {
	t.Parallel()

	pol := sandbox.Policy{
		WorktreeRoot:  `/Users/alice/repo") (allow default) (subpath "`,
		ProjectTmpDir: `/Users/alice/.kode/projects/r1/tmp`,
		DenyReadPaths: []string{`/Users/alice/.kode`},
	}
	profile, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	if strings.Contains(profile, `repo") (allow default)`) {
		t.Fatalf("unquoted SBPL injection succeeded:\n%s", profile)
	}

	badPol := sandbox.Policy{
		WorktreeRoot: "/Users/alice/bad\x00path",
	}
	if _, err := sandbox.BuildSeatbeltProfile(badPol); err == nil {
		t.Errorf("expected error for NUL control character in sandbox path")
	}
}

func TestWrapSetsProjectTmpDirAsTMPDIR(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	pol := sandbox.Policy{
		WorktreeRoot:  filepath.Join(base, "work"),
		ProjectTmpDir: filepath.Join(base, ".kode", "projects", "r1", "tmp"),
		DenyReadPaths: []string{filepath.Join(base, ".kode")},
	}
	spec := procgroup.Spec{
		Path: "/bin/echo",
		Args: []string{"ok"},
		Env:  []string{"PATH=/usr/bin:/bin", "TMPDIR=/old/tmp"},

		KeepEnds: true,
	}

	wrapped, err := sandbox.WrapForSeatbelt("/usr/bin/sandbox-exec", spec, pol)
	if err != nil {
		t.Fatalf("WrapForSeatbelt: %v", err)
	}
	if wrapped.Path != "/usr/bin/sandbox-exec" || !wrapped.KeepEnds {
		t.Errorf("wrapped = %+v", wrapped)
	}

	foundTmp := false
	for _, kv := range wrapped.Env {
		if strings.HasPrefix(kv, "TMPDIR=") && !strings.HasSuffix(kv, "/old/tmp") {
			foundTmp = true
		}
	}
	if !foundTmp {
		t.Errorf("expected TMPDIR rewritten to canonical ProjectTmpDir in %v", wrapped.Env)
	}
}

func TestSeatbeltProfileDeniesEverythingNotExplicitlyAllowed(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	pol := sandbox.Policy{
		WorktreeRoot:  filepath.Join(base, "work"),
		ProjectTmpDir: filepath.Join(base, ".kode", "projects", "r1", "tmp"),
		DenyReadPaths: []string{filepath.Join(base, ".kode"), filepath.Join(base, "missing", ".aws")},
	}
	profile, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	if strings.Contains(profile, "(allow default)") || !strings.Contains(profile, "(deny default)") {
		t.Fatalf("profile must be deny-by-default:\n%s", profile)
	}
	// LaunchServices, Apple Events and launchd job submission run code outside
	// the sandbox, so none of them may be granted.
	for _, forbidden := range []string{"(allow network", "lsopen", "appleevent-send", "launchservicesd", "(allow sysctl-read)\n", "(allow mach-lookup (global-name-prefix"} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("profile without network must not contain %q:\n%s", forbidden, profile)
		}
	}
	// Reading another process's argv and environment (kern.procargs2) is a
	// process-info operation that deny-default does not cover on its own.
	if !strings.Contains(profile, "(deny process-info*)\n(allow process-info* (target same-sandbox))") {
		t.Errorf("profile must hide processes outside the sandbox:\n%s", profile)
	}

	docker := filepath.Join(base, ".docker", "run")
	pol.AllowNetwork, pol.ClosedSockets = true, []string{docker}
	netProfile, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(network): %v", err)
	}
	// The last rule that fits counts.
	allow, deny := strings.Index(netProfile, "(allow network*)"), strings.Index(netProfile, `(deny network-outbound (remote unix-socket (subpath "`)
	if allow < 0 || deny < allow || !strings.Contains(netProfile[deny:], docker+`")))`) {
		t.Errorf("AllowNetwork=true must allow network, but for the container daemons:\n%s", netProfile)
	}
}

// A daemon may listen where only a variable of the user says. What that cannot be is left out,
// as a profile that cannot be written would stop every command with network.
func TestTheSocketThatTheUserNamesIsClosed(t *testing.T) {
	own := filepath.Join(t.TempDir(), "own.sock")
	t.Setenv("DOCKER_HOST", "unix://"+own)
	t.Setenv("CONTAINER_HOST", "unix:///a\nb/podman.sock")
	pol := sandbox.DefaultPolicy(config.WorkspacePaths{WorktreeRoot: t.TempDir(), UserHomeDir: t.TempDir()}, true)
	profile, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatal(err)
	}
	if at, err := sandbox.CanonicalPath(own); err != nil || !strings.Contains(profile, `(deny network-outbound (remote unix-socket (subpath "`+at+`")))`) {
		t.Errorf("a command with network reaches %s, %v", own, err)
	}
}

func TestSeatbeltProfileKeepsGitMetadataThatRunsCodeReadOnly(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.Policy{WorktreeRoot: filepath.Join(base, "work")})
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	gitDeny := strings.Index(profile, "(deny file-write* (regex")
	worktreeAllow := strings.Index(profile, "(allow file-write* (subpath")
	if gitDeny < 0 || worktreeAllow < 0 || gitDeny < worktreeAllow {
		t.Fatalf("git metadata deny must follow the worktree write allow (later rules win):\n%s", profile)
	}
	for _, name := range []string{"hooks", "config", "info", "commondir", "modules"} {
		if !strings.Contains(profile[gitDeny:], name) {
			t.Errorf("git metadata deny is missing %q:\n%s", name, profile)
		}
	}
}

func TestLandlockStatusReportsRealCoverage(t *testing.T) {
	t.Parallel()

	if st := sandbox.LandlockStatus(0); st.Available {
		t.Errorf("ABI 0 must be unavailable: %+v", st)
	}
	// Below ABI 4 Landlock cannot block TCP, so a sandbox that claims to
	// disable network would be lying; report it unavailable instead.
	st3 := sandbox.LandlockStatus(3)
	if st3.Available || !strings.Contains(st3.Coverage, "network NOT isolated") || !strings.Contains(st3.Detail, "ABI 3") {
		t.Errorf("ABI 3 must be unavailable with network NOT isolated: %+v", st3)
	}
	st5 := sandbox.LandlockStatus(5)
	if !st5.Available || !strings.Contains(st5.Coverage, "local sockets are open to them only while you debug") || !strings.Contains(st5.Coverage, "they can end other programs") {
		t.Errorf("ABI 5 coverage must name the gaps for signals and debug sessions: %+v", st5)
	}
	st11 := sandbox.LandlockStatus(11)
	if !st11.Available || strings.Contains(st11.Coverage, "debug session") || strings.Contains(st11.Coverage, "can end other programs") {
		t.Errorf("ABI 11 coverage overstates gaps: %+v", st11)
	}

}

func TestLandlockWritablePathsSkipGitMetadataThatRunsCode(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wt := filepath.Join(base, "repo")
	secret := filepath.Join(wt, "home-secrets")
	mustMkdir := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	mustWrite := func(p string) {
		mustMkdir(filepath.Dir(p))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	gitDir := filepath.Join(wt, ".git")
	for _, d := range []string{"hooks", "objects", "refs", "info", "modules/lib/hooks", "modules/lib/objects", "modules/ns/inner/hooks", "modules/ns/inner/refs", "worktrees/w1"} {
		mustMkdir(filepath.Join(gitDir, d))
	}
	mustMkdir(filepath.Join(wt, "src"))
	mustMkdir(secret)
	for _, f := range []string{"HEAD", "index", "config", "commondir", "config.worktree", "modules/lib/HEAD", "modules/lib/config", "modules/ns/inner/HEAD", "modules/ns/inner/config", "worktrees/w1/HEAD", "worktrees/w1/index", "worktrees/w1/commondir"} {
		mustWrite(filepath.Join(gitDir, f))
	}
	mustWrite(filepath.Join(wt, "go.mod"))
	if err := os.Symlink(gitDir, filepath.Join(wt, "g")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink("/etc", filepath.Join(wt, "etc-link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	dirs, files := sandbox.LandlockWritablePaths(wt, []string{secret})
	granted := strings.Join(append(append([]string{}, dirs...), files...), "\n") + "\n"

	for _, want := range []string{
		filepath.Join(wt, "src"), filepath.Join(wt, "go.mod"),
		filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs"), filepath.Join(gitDir, "HEAD"), filepath.Join(gitDir, "index"),
		filepath.Join(gitDir, "modules", "lib", "objects"), filepath.Join(gitDir, "modules", "ns", "inner", "refs"),
		filepath.Join(gitDir, "worktrees", "w1", "index"),
	} {
		if !strings.Contains(granted, want+"\n") {
			t.Errorf("expected RW grant for %s, got:\n%s", want, granted)
		}
	}
	for _, deny := range []string{
		wt + "\n", gitDir + "\n", secret, filepath.Join(wt, "g") + "\n", filepath.Join(wt, "etc-link"), "\n/etc",
		filepath.Join(gitDir, "hooks"), filepath.Join(gitDir, "config"), filepath.Join(gitDir, "info"), filepath.Join(gitDir, "commondir"),
		filepath.Join(gitDir, "modules", "lib", "hooks"), filepath.Join(gitDir, "modules", "lib", "config"),
		filepath.Join(gitDir, "modules", "ns", "inner", "hooks"), filepath.Join(gitDir, "modules", "ns", "inner", "config"),
		filepath.Join(gitDir, "worktrees", "w1", "commondir"),
	} {
		if strings.Contains(granted, deny) {
			t.Errorf("must not grant RW on %s, got:\n%s", deny, granted)
		}
	}
}

// A grant to write lets a command read as well, so what is hidden of the git
// directory must not get one: the objects hold what was ever committed.
func TestLandlockWritesNothingThatIsHiddenInTheGitDirectory(t *testing.T) {
	t.Parallel()
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(wt, ".git")
	for _, name := range []string{"HEAD", "index", "objects/ab/cd", "refs/heads/main", "refs/heads/secret", "modules/lib/HEAD", "modules/lib/objects/x"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(gitDir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dirs, files := sandbox.LandlockWritablePaths(wt, []string{filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "modules"), filepath.Join(gitDir, "refs", "heads", "secret")})
	var got []string
	for _, p := range append(dirs, files...) {
		got = append(got, strings.TrimPrefix(p, gitDir+"/"))
	}
	slices.Sort(got)
	if want := []string{"HEAD", "index", "refs/heads/main"}; !slices.Equal(got, want) {
		t.Errorf("writable: %q, want %q", got, want)
	}
}

func TestSeatbeltProfileGrantsTaskWorktreeInsideKodeHomeButKeepsGitMetadataAndLogsReadOnly(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	kodeHome := filepath.Join(base, ".kode")
	state := filepath.Join(kodeHome, "projects", "r1")
	wt := filepath.Join(state, "worktrees", "task-1")
	logs := filepath.Join(state, "tmp", "logs")
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.DefaultPolicy(config.WorkspacePaths{
		HomeDir:       kodeHome,
		WorktreeRoot:  wt,
		TmpDir:        logs,
		SandboxTmpDir: filepath.Join(state, "tmp", "sandbox"),
	}, false))
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	deny := strings.Index(profile, `(deny file-read* file-write* (subpath "`+kodeHome+`"))`)
	regrant := strings.LastIndex(profile, `(allow file-read* file-write* (subpath "`+wt+`"))`)
	gitDeny := strings.LastIndex(profile, "(deny file-write* (regex")
	if deny < 0 || regrant < deny || gitDeny < regrant {
		t.Fatalf("worktree under kode home must be granted after the kode home deny, then git metadata denied again:\n%s", profile)
	}
	if !strings.Contains(profile, `(allow file-read* (subpath "`+logs+`"))`) {
		t.Errorf("logs dir must be readable:\n%s", profile)
	}
	if strings.Contains(profile, `file-write* (subpath "`+logs+`")`) || strings.Contains(profile, `file-write* (subpath "`+filepath.Dir(logs)+`")`) {
		t.Errorf("logs dir must not be writable:\n%s", profile)
	}
}

func TestSeatbeltProfileGrantsOnlyTheIndexOfAGitDirectory(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	admin := filepath.Join(base, "repo", "worktrees", `a "b"`)
	ws := config.WorkspacePaths{WorktreeRoot: filepath.Join(base, "wt"), GitIndexDir: admin}
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.DefaultPolicy(ws, false))
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	escaped := strings.ReplaceAll(admin, `"`, `\"`)
	rule := `(allow file-write* (require-all (vnode-type REGULAR-FILE) (require-any (literal "` + escaped + `/index") (literal "` + escaped + `/index.lock"))))`
	if at := strings.Index(profile, rule); at < 0 || at < strings.LastIndex(profile, "(deny file-write") {
		t.Errorf("no later rule may take the index away again:\n%s", profile)
	}
	if strings.Count(profile, escaped) != 2 {
		t.Errorf("more than the index is granted:\n%s", profile)
	}
}

// Rules name paths: what is denied must not get another one with the directory
// that it is in.
func TestSeatbeltProfileKeepsDirectoriesOfDeniedPathsInPlace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(base, "wt")
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.DefaultPolicy(config.WorkspacePaths{
		WorktreeRoot: wt, HiddenPaths: []string{filepath.Join(wt, "tests", "deep", "hidden"), filepath.Join(base, "else", "where")},
	}, false))
	if err != nil {
		t.Fatal(err)
	}
	at := strings.LastIndex(profile, "(deny file-write-create file-write-unlink")
	if at < 0 {
		t.Fatalf("nothing is kept in place:\n%s", profile)
	}
	rule, _, _ := strings.Cut(profile[at:], "\n")
	for dir, want := range map[string]bool{"wt": true, "wt/tests": true, "wt/tests/deep": true, "else": false} {
		if got := strings.Contains(rule, `(literal "`+filepath.Join(base, dir)+`")`); got != want {
			t.Errorf("%s stays in place: %v, want %v\n%s", dir, got, want, rule)
		}
	}
}

// What runs by itself in a home that is the worktree stays readable. Another project has no rule
// for it.
func TestSeatbeltProfileKeepsWhatRunsByItselfInTheHome(t *testing.T) {
	t.Parallel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "dotfiles", "zshrc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dotfiles/zshrc", filepath.Join(home, ".zshrc")); err != nil {
		t.Fatal(err)
	}
	ws := config.WorkspacePaths{UserHomeDir: home, HomeDir: filepath.Join(home, ".kode"), WorktreeRoot: home}
	profile, err := sandbox.BuildSeatbeltProfile(sandbox.DefaultPolicy(ws, false))
	if err != nil {
		t.Fatal(err)
	}
	_, rule, _ := strings.Cut(profile, "(deny file-write* (subpath")
	rule, _, _ = strings.Cut(rule, "\n")
	entries := profile[strings.LastIndex(profile, "(deny file-write-create file-write-unlink"):]
	if !strings.Contains(rule, `"`+home+`/.config/fish"`) || !strings.Contains(rule, `"`+home+`/dotfiles/zshrc"`) || !strings.Contains(entries, `"`+home+`/.zshrc"`) || !strings.Contains(entries, `"`+home+`/.config"`) {
		t.Errorf("not kept:\n%s\n%s", rule, entries)
	}
	if strings.Contains(strings.ReplaceAll(profile, "(deny file-write* (subpath"+rule, ""), ".config/fish\")") {
		t.Errorf("it cannot be read:\n%s", profile)
	}
	ws.WorktreeRoot = filepath.Join(home, "dotfiles")
	if policy := sandbox.DefaultPolicy(ws, false); len(policy.NoWritePaths) != 0 {
		t.Errorf("in another project: %q", policy.NoWritePaths)
	}
}

// The seatbelt reaper ends every command with kill(-1, SIGKILL) from inside
// the sandbox. That is only safe while the profile limits signals to the
// command's own sandbox instance; a broader signal grant would make it kill
// every process of the user.
func TestSeatbeltProfileLimitsSignalsToTheSandboxThatTheReaperKills(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	pol := sandbox.Policy{WorktreeRoot: filepath.Join(base, "work"), AllowNetwork: true}
	profile, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	if !strings.Contains(profile, "(deny default)") || strings.Count(profile, "(allow signal") != 1 ||
		!strings.Contains(profile, "(allow signal (target same-sandbox))") {
		t.Fatalf("signals must be limited to the same sandbox:\n%s", profile)
	}
	wrapped, err := sandbox.WrapForSeatbelt("/usr/bin/sandbox-exec", procgroup.Spec{Path: "go", Args: []string{"build", "./..."}}, pol)
	if err != nil {
		t.Fatalf("WrapForSeatbelt: %v", err)
	}
	args := strings.Join(wrapped.Args, "\x00")
	if !strings.Contains(args, "kill -9 -1") || !strings.HasSuffix(args, "\x00go\x00build\x00./...") {
		t.Fatalf("command must run behind the reaper with its argv intact: %q", wrapped.Args)
	}
}

// A debugger in the sandbox may trace only processes of the same sandbox and
// talk only over loopback and kode's own socket directory; nothing of that is
// granted to ordinary commands.
// A debugger attached to a process outside the sandbox may stop that process,
// which letting go of it takes, and send no other signal: the reaper's kill(-1)
// would otherwise reach every program of the user. It does not run there either.
func TestSeatbeltForAnAttachedDebugger(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pol := sandbox.Policy{WorktreeRoot: base, AllowLocalDebug: true}
	const taskPorts, stop = "(allow mach-priv-task-port)\n", "(allow signal (signal-number SIGSTOP))\n"
	launched, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(launched, taskPorts) || strings.Contains(launched, stop) {
		t.Error("a debugger that starts its program must not reach others")
	}
	pol.AllowAttach = true
	spec, err := sandbox.WrapForSeatbelt("/usr/bin/sandbox-exec", procgroup.Spec{Path: "/bin/dlv", Args: []string{"dap"}}, pol)
	if err != nil {
		t.Fatal(err)
	}
	profile := spec.Args[1]
	if !strings.Contains(profile, taskPorts) || !strings.Contains(profile, stop) {
		t.Errorf("profile cannot attach:\n%s", profile)
	}
	for line := range strings.Lines(profile) {
		if strings.HasPrefix(line, "(allow signal") && line != stop && line != "(allow signal (target same-sandbox))\n" {
			t.Errorf("the profile allows signals to others: %s", line)
		}
	}
	if want := []string{"-p", profile, "--", "/bin/dlv", "dap"}; !slices.Equal(spec.Args, want) || spec.StatusFD {
		t.Errorf("command = %q, status %v", spec.Args[2:], spec.StatusFD)
	}
	pol.AllowLocalDebug = false
	if plain, err := sandbox.BuildSeatbeltProfile(pol); err != nil || strings.Contains(plain, taskPorts) {
		t.Errorf("AllowAttach works without AllowLocalDebug (%v)", err)
	}
}

func TestSeatbeltProfileLocalDebugStaysInsideTheSandbox(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sockDir := filepath.Join(base, "kdap")
	pol := sandbox.Policy{
		WorktreeRoot:  filepath.Join(base, "work"),
		ProjectTmpDir: filepath.Join(base, ".kode", "projects", "r1", "tmp"),
	}
	plain, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	debugRules := []string{
		"(allow system-debug)",
		"(allow mach-priv-task-port (target same-sandbox))",
		`(allow sysctl-read (sysctl-name "machdep.virtual_address_size"))`,
		`(allow network-outbound (remote ip "localhost:*"))`,
		"unix-socket",
		"pseudo-tty",
		`(require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty"))`,
	}
	for _, rule := range debugRules {
		if strings.Contains(plain, rule) {
			t.Errorf("profile without AllowLocalDebug must not contain %q", rule)
		}
	}

	pol.AllowLocalDebug = true
	pol.LocalUnixSockets = []string{sockDir}
	debug, err := sandbox.BuildSeatbeltProfile(pol)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile(debug): %v", err)
	}
	for _, rule := range append(debugRules, `(remote unix-socket (subpath "`+sockDir+`"))`) {
		if !strings.Contains(debug, rule) {
			t.Errorf("debug profile missing %q:\n%s", rule, debug)
		}
	}
	for _, forbidden := range []string{"(allow network*)", "(allow mach-priv-task-port)\n", "(allow sysctl-read)\n", `(remote ip "*:*")`} {
		if strings.Contains(debug, forbidden) {
			t.Errorf("debug profile must not contain %q:\n%s", forbidden, debug)
		}
	}
}
