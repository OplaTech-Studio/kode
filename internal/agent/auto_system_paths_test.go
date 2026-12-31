package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// newPlainAuthorizer builds an Authorizer over a bare worktree with one file,
// without the symlinks of newFixture (whose "o" would turn "ps -eo" into an
// outside path).
func newPlainAuthorizer(t testing.TB, cfg config.PermissionsConfig, sandbox bool) (*agent.Authorizer, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "repo")
	kodeHome := filepath.Join(base, ".kode")
	for _, d := range []string{worktree, kodeHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, "x"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	permFile := filepath.Join(kodeHome, "projects", "-repo", "permissions.yaml")
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:               "zsh",
		Config:              cfg,
		WorktreeRoot:        worktree,
		HomeKodeDir:         kodeHome,
		PermissionsFilePath: permFile,
		SandboxAvailable:    sandbox,
		PackageDirs:         config.PackageDirs(userHome(t)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth, worktree, permFile
}

// systemReads only read machine state, installed software or public /etc
// files; the first two are what three parallel task sub-agents ran on Linux.
var systemReads = []string{
	"free -m; grep -E 'MemTotal|MemAvailable|SwapTotal' /proc/meminfo; ps -eo pid,rss,comm --sort=-rss | head -15",
	"ls /proc | head; ls /sys/fs/cgroup 2>/dev/null | head",
	"cat /proc/loadavg /proc/uptime /proc/version",
	"grep -c processor /proc/cpuinfo",
	"cat /proc/pressure/memory /proc/sys/kernel/osrelease /proc/net/dev",
	"cat /proc/self/status | grep VmRSS",
	"cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max",
	"ls /sys/class/net && cat /sys/devices/system/cpu/online",
	"cat /sys/fs/cgroup/*.max",
	"cc -I/usr/include x.c",
	"head -50 /usr/include/stdio.h",
	"grep -rn sysconf /usr/include",
	"ls /usr/include/*.h | head",
	"dd if=/etc/passwd of=out",
	"cat /etc/os-release /etc/hosts",
	"cat /etc/host*", // matches /etc/hosts on macOS and Linux
	"ls -la /etc",
	"go env GOROOT && ls /usr/local/go/src | head",
}

// secretOrWriteUses must keep asking in auto mode with a sandbox.
var secretOrWriteUses = []reasonCase{
	{"cat /proc/self/environ", "reads /proc/self/environ outside the workspace"},
	{"cat /proc/thread-self/environ", "/proc/thread-self/environ"},
	{"cat /proc/1/cmdline", "reads /proc/1/cmdline outside the workspace"},
	{"tr '\\0' ' ' < /proc/1/environ", "/proc/1/environ"},
	{"cat /proc/$$/environ", "reads /proc outside the workspace"},
	{"cat /proc/*/cmdline", "/proc/*/cmdline"},
	{"grep -r KEY /proc", "reads /proc outside the workspace"},
	{"ls /proc/1/fd", "/proc/1/fd"},
	{"cat /proc/self/maps", "/proc/self/maps"},
	{"cat /proc/self/root/etc/passwd", "/proc/self/root/etc/passwd"},
	{"cat /proc/sys/../1/environ", "/proc/sys/../1/environ"},
	{"cat ~/.ssh/id_rsa", "reads ~/.ssh/id_rsa outside the workspace"},
	{"cat ~/other-project/.env", "~/other-project/.env"},
	{"ls ~", "reads ~ outside the workspace"},
	{"cat /home/someone/.bashrc", "/home/someone/.bashrc"},
	{"cat /root/.bash_history", "/root/.bash_history"},
	{"cat /etc/shadow", "reads /etc/shadow outside the workspace"},
	{"cat /etc/gshadow", "/etc/gshadow"},
	{"cat /etc/sudoers.d/admins", "/etc/sudoers.d/admins"},
	{"cat /etc/ssh/ssh_host_ed25519_key", "/etc/ssh/ssh_host_ed25519_key"},
	{"ls /etc/ssl/private", "/etc/ssl/private"},
	{"grep -r password /etc", "reads /etc outside the workspace"},
	{"cat /etc/$NAME", "reads /etc outside the workspace"},
	{"cat /var/lib/docker/secrets/db", "/var/lib/docker/secrets/db"},
	{"tail /var/log/syslog", "/var/log/syslog"},
	{"cat /tmp/session-token", "/tmp/session-token"},
	{"ls /", "reads / outside the workspace"},
	{"grep -r token /", "reads / outside the workspace"},
	{"echo x > /etc/foo", "writes /etc/foo outside the workspace"},
	{"echo 3 >> /proc/sys/vm/drop_caches", "writes /proc/sys/vm/drop_caches outside the workspace"},
	{"cp x /usr/local/bin", "writes /usr/local/bin outside the workspace"},
	{"cp /usr/share/dict/words x", "writes /usr/share/dict/words outside the workspace"},
	{"go build -o x . && mv x /usr/local/bin/x", "writes /usr/local/bin/x outside the workspace"},
	{"tee /usr/local/etc/x.conf < x", "writes /usr/local/etc/x.conf outside the workspace"},
	{"sed -i s/a/b/ /etc/hosts", "writes /etc/hosts outside the workspace"},
	{"dd if=x of=/usr/x", "writes /usr/x outside the workspace"},
	{"cd /usr/include && cat ../../etc/shadow", "changes to /usr/include outside the workspace"},
	{"pushd /etc", "changes to /etc outside the workspace"},
	{"cat /usr/*/../../etc/shadow", "outside the workspace"},
	{"cat /usr/$(cat x)", "outside the workspace"},
	{"cat /proc/$(cat x)", "outside the workspace"},
	{"x=cd; $x && cat other/notes.txt", "outside the workspace"},
	{"x=cd; d=$(cat x); builtin $x -q $d && cat other/notes.txt", "used with options that require approval"},
}

func TestShellAutoModeLetsTheSandboxReadSystemFiles(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	for _, cmd := range systemReads {
		t.Run(cmd, func(t *testing.T) {
			plan := auth.EvaluateShell(cmd)
			if plan.Decision != agent.DecisionAllow {
				t.Fatalf("Decision = %v, want Allow (reason=%q)", plan.Decision, plan.Reason)
			}
			if plan.Reason != "" {
				t.Errorf("Reason = %q, want none for an allowed command", plan.Reason)
			}
		})
	}
}

func TestShellAutoModeStillAsksForSecretsAndOutsideWrites(t *testing.T) {
	t.Parallel()
	auth, worktree, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// A link in the repository into the home directory is judged by where it
	// lands.
	if err := os.Symlink(home, filepath.Join(worktree, "h")); err != nil {
		t.Fatal(err)
	}
	f := fixture{auth: auth, worktree: worktree}
	runAutoReviewCases(t, f, append(secretOrWriteUses, reasonCase{"cat h/.bashrc", "reads h/.bashrc outside the workspace"}))
}

func TestShellSystemReadsStillAskOutsideAutoModeOrWithoutSandbox(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode    string
		sandbox bool
	}{
		{"auto", false},
		{"default", true},
		{"acceptEdits", true},
		{"plan", true},
	} {
		auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: tc.mode}, tc.sandbox)
		for _, cmd := range systemReads {
			if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAsk {
				t.Errorf("%s (sandbox=%v): %q = %v, want Ask", tc.mode, tc.sandbox, cmd, plan.Decision)
			}
		}
	}
}

func TestShellDenyRulesWinOverSystemReads(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{"free"}}, true)
	plan := auth.EvaluateShell(systemReads[0])
	if plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, "blocked by a deny rule") {
		t.Fatalf("Decision = %v (%q), want Deny by the free rule", plan.Decision, plan.Reason)
	}
}

func TestShellAutoModeAsksForAGlobThatMatchesNothingYet(t *testing.T) {
	t.Parallel()
	auth, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// A directory that does not exist on this machine, like ~/.ssh on a fresh
	// CI runner: the glob matches nothing now, but the shell may still read
	// whatever appears there, so it is judged by its directory.
	missing := filepath.Join(home, ".kode-test-missing-"+strconv.Itoa(os.Getpid()))
	for _, cmd := range []string{
		"for f in " + missing + "/*; do cat $f; done",
		"cat " + missing + "/*",
		"for f in /etc/kode-test-missing-dir/*; do cat $f; done",
	} {
		if plan := auth.EvaluateShell(cmd); stopped(plan) != agent.DecisionAsk {
			t.Errorf("%q = %v, want Ask", cmd, plan.Decision)
		}
	}
}

// All of these were refused in real work, each as a path outside the workspace.
func TestAutoModeTakesNoTextForAPath(t *testing.T) {
	t.Parallel()
	auth, worktree, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		`find . -name '*.go' -path '/x/*'`,
		`ls "/Applications/Google Chrome.app"`,
		`chmod +x "$TMPDIR/run.sh" && "$TMPDIR/run.sh" && cat x`, // no cd has a slash in its name
		"grep -rn Cancel " + home + "/go/pkg/mod/golang.org/x/tools*/** | head",
	}
	refused := []string{
		`x=cd; "$x" /etc && cat passwd`, "x='cd /etc'; $x/ && cat passwd",
		"echo /opt/x | xargs cat", "echo ~/.ssh/*", "echo x > ~/x", "find /private/var -name x", "sed -i.bak '/x/d' /etc/hosts",
		"cat " + home + "/go/pkg/mod/*/../../../.netrc",
	}
	// The empty word is the suffix of BSD sed. GNU sed takes it for the script,
	// and the next word for a file.
	allowed = append(allowed, "sed -i '' -e '/abc/d' x")
	blank := []string{`sed -i '' '/^func X(/{/}/q;}' x`, `sed -i '' '/"github.com\/x"/d' x`}
	if runtime.GOOS == "linux" {
		refused = append(refused, blank...)
	} else {
		allowed = append(allowed, blank...)
		refused = append(refused, "sed -i '' /etc/hosts x", "sed -i '' '/x/d' /etc/hosts")
	}
	for _, cmd := range allowed {
		if plan := auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
			t.Errorf("%q = %v (%s), want Allow", cmd, plan.Decision, plan.Reason)
		}
	}
	for _, cmd := range refused {
		plan := auth.EvaluateShell(cmd)
		if plan.Decision == agent.DecisionAllow || !strings.Contains(plan.Reason, "Stay in the workspace, "+worktree+",") {
			t.Errorf("%q = %v (%s), want it refused with the place to work in", cmd, plan.Decision, plan.Reason)
		}
	}
}
