//go:build integration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// makeIn runs the repository's Makefile from dir, away from the caller's make
// flags and with its own temp directory, where golangci-lint keeps its lock,
// and returns what it printed.
func makeIn(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "make", append([]string{"-f", filepath.Join(repoRootDir(t), "Makefile")}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "MAKEFLAGS=", "MFLAGS=", "TMPDIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A package that is built but not matched by ./... is linted, tested and
// scanned by nothing, so make packages must name it.
func TestMakePackagesNamesEveryUncheckedPackage(t *testing.T) {
	t.Parallel()
	const (
		goMod = "module example.test/m\n\ngo 1.25\n"
		lib   = "package warm\n\nconst Name = \"warm\"\n"
		use   = "package main\n\nimport _ %q\n\nfunc main() {}\n"
	)
	importing := func(path string) string { return strings.Replace(use, "%q", `"`+path+`"`, 1) }

	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string // the directory reported, "" when the module is clean
	}{
		{"clean module", map[string]string{"go.mod": goMod, "main.go": importing("example.test/m/warm"), "warm/warm.go": lib}, ""},
		{"testdata", map[string]string{"go.mod": goMod, "main.go": importing("example.test/m/testdata/warm"), "testdata/warm/warm.go": lib},
			"testdata/warm"},
		{"underscore directory", map[string]string{"go.mod": goMod, "main.go": importing("example.test/m/_warm"), "_warm/warm.go": lib}, "_warm"},
		{"ignored in go.mod", map[string]string{"go.mod": goMod + "\nignore ./warm\n", "main.go": importing("example.test/m/warm"), "warm/warm.go": lib},
			"warm"},
		{"hidden module behind replace", map[string]string{
			"go.mod":       goMod + "\nrequire example.invalid/warm v0.0.0\n\nreplace example.invalid/warm => ./.warm\n",
			"main.go":      importing("example.invalid/warm"),
			".warm/go.mod": "module example.invalid/warm\n\ngo 1.25\n", ".warm/warm.go": lib,
		}, ".warm"},
		{"the command itself ignored in go.mod", map[string]string{
			"go.mod": goMod + "\nignore ./cmd/kode\n", "cmd/kode/main.go": "package main\n\nfunc main() {}\n", "warm/warm.go": lib,
		}, "cmd/kode"},
		{"imported on linux only", map[string]string{
			"go.mod": goMod, "main.go": "package main\n\nfunc main() {}\n",
			"warm_linux.go": "package main\n\nimport _ \"example.test/m/_warm\"\n", "_warm/warm.go": lib,
		}, "_warm"},
		{"imported by a test only", map[string]string{
			"go.mod": goMod, "main.go": "package main\n\nfunc main() {}\n",
			"main_test.go": "package main\n\nimport _ \"example.test/m/_warm\"\n", "_warm/warm.go": lib,
		}, "_warm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := makeIn(t, writeTree(t, tc.files), "packages")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("make packages = %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, "/"+tc.want+"\n") {
				t.Fatalf("make packages = %v, want it to fail naming %s\n%s", err, tc.want, out)
			}
		})
	}
}

// deadcode fails when it finds no command to start from; a pipe would drop that
// failure and leave nothing dead.
func TestMakeDeadcodeFailsWithoutACommand(t *testing.T) {
	t.Parallel()
	const baseline = "cmd/kode/testdata/deadcode_baseline.txt"
	dir := writeTree(t, map[string]string{
		"go.mod":                readRepoFile(t, "go.mod") + "\nignore ./cmd/kode\n",
		"go.sum":                readRepoFile(t, "go.sum"),
		"cmd/kode/main.go":      "package main\n\nfunc main() {}\n",
		"internal/warm/warm.go": "package warm\n\n// Unused is never called.\nfunc Unused() {}\n",
		baseline:                "# none\n",
	})
	out, err := makeIn(t, dir, "deadcode", "DEADCODE_BASELINE="+baseline)
	if err == nil || !strings.Contains(out, "no main packages") {
		t.Fatalf("make deadcode = %v, want it to fail\n%s", err, out)
	}
}

// A file that only cgo, or only one platform, compiles is judged by the builds
// that do compile it; a function another build reaches is not dead.
func TestMakeDeadcodeSeesFilesOneBuildCompiles(t *testing.T) {
	t.Parallel()
	const baseline = "cmd/kode/testdata/deadcode_baseline.txt"
	dir := writeTree(t, map[string]string{
		"go.mod": readRepoFile(t, "go.mod"),
		"go.sum": readRepoFile(t, "go.sum"),
		"cmd/kode/main.go": "package main\n\nimport \"github.com/OplaTech-Studio/kode/internal/warm\"\n\n" +
			"func main() { warm.Used() }\n",
		"internal/warm/warm.go":       "package warm\n\n// Used is called.\nfunc Used() { perBuild() }\n\nfunc calledOnLinux() {}\n",
		"internal/warm/with.go":       "//go:build cgo\n\npackage warm\n\nfunc perBuild() {}\n\nfunc DeadWithCgo() {}\n",
		"internal/warm/without.go":    "//go:build !cgo\n\npackage warm\n\nfunc perBuild() {}\n",
		"internal/warm/warm_linux.go": "package warm\n\nfunc init() { calledOnLinux() }\n\nfunc DeadOnLinux() {}\n",
		baseline:                      "# none\n",
	})
	out, err := makeIn(t, dir, "deadcode", "DEADCODE_BASELINE="+baseline)
	if err == nil {
		t.Fatalf("make deadcode passed\n%s", out)
	}
	for _, dead := range []string{"internal/warm DeadWithCgo\n", "internal/warm DeadOnLinux\n"} {
		if !strings.Contains(out, dead) {
			t.Errorf("%q is not reported", dead)
		}
	}
	for _, live := range []string{"calledOnLinux", "perBuild"} {
		if strings.Contains(out, live) {
			t.Errorf("%s is reached by a build, yet reported", live)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}

// darwin without cgo is a build README documents: a file that only it compiles
// must pass through a lint pass like any other.
func TestMakeLintReadsDarwinFilesBuiltWithoutCgo(t *testing.T) {
	t.Parallel()
	dir := writeTree(t, map[string]string{
		"go.mod":                 readRepoFile(t, "go.mod"),
		"go.sum":                 readRepoFile(t, "go.sum"),
		golangciConfigPath:       readRepoFile(t, golangciConfigPath),
		"internal/textutil/t.go": "package textutil\n",
		"internal/textutil/warm.go": "//go:build darwin && !cgo\n\npackage textutil\n\nimport \"os\"\n\n" +
			"func init() { _ = os.Getenv(\"WARM\") }\n",
	})
	out, err := makeIn(t, dir, "lint")
	if err == nil || !strings.Contains(out, "warm.go:") {
		t.Fatalf("make lint = %v, want warm.go reported\n%s", err, out)
	}
}

// golangci-lint keeps one lock in the temp directory, so another run on the
// machine would otherwise fail the tests that run make lint.
func TestMakeInDoesNotShareTheLinterLock(t *testing.T) {
	shared := t.TempDir()
	t.Setenv("TMPDIR", shared)
	lock, err := os.Create(filepath.Join(shared, "golangci-lint.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	dir := writeTree(t, map[string]string{
		"go.mod":                 readRepoFile(t, "go.mod"),
		"go.sum":                 readRepoFile(t, "go.sum"),
		golangciConfigPath:       readRepoFile(t, golangciConfigPath),
		"internal/textutil/t.go": "package textutil\n",
	})
	if out, err := makeIn(t, dir, "lint"); err != nil {
		t.Fatalf("make lint = %v\n%s", err, out)
	}
}

// gitCommit makes dir a repository whose HEAD holds its files.
func gitCommit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-qm", "a"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// A ratchet that gives no verdict judged nothing, however it exits.
func TestMakeRatchetNeedsItsVerdict(t *testing.T) {
	t.Parallel()
	const silent = "package main\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(*testing.M) { os.Exit(0) }\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.test/m\n\ngo 1.25\n", "cmd/kode/m_test.go": silent})
	gitCommit(t, dir)
	out, err := makeIn(t, dir, "ratchet", "BASE=HEAD", "CI=")
	if err == nil || !strings.Contains(out, "ratchet: the run gave no verdict") {
		t.Fatalf("make ratchet = %v\n%s", err, out)
	}
}

// In CI a ratchet whose base is HEAD compares a commit with itself and passes
// whatever it holds.
func TestMakeRatchetRefusesToCompareHeadWithItselfInCI(t *testing.T) {
	t.Parallel()
	dir := writeTree(t, map[string]string{"a": "a\n"})
	gitCommit(t, dir)
	out, err := makeIn(t, dir, "ratchet", "BASE=HEAD", "CI=true")
	if err == nil || !strings.Contains(out, "HEAD is HEAD itself, nothing to compare with") {
		t.Fatalf("make ratchet BASE=HEAD in CI = %v\n%s", err, out)
	}
}

// An init of a test file can end the test binary with status 0 before a single
// gate runs, and go test reports such a package as ok. make test counts the
// passing gates from outside that binary.
func TestMakeTestNeedsBothRepositoryGatesToRun(t *testing.T) {
	t.Parallel()
	const (
		goMod = "module example.test/m\n\ngo 1.25\n"
		gates = "package main\n\nimport \"testing\"\n\nfunc TestArchitectureGatesOnRepository(*testing.T) {}\n\n" +
			"func TestQualityGatesOnRepository(*testing.T) {}\n"
		exits = "package main\n\nimport \"os\"\n\nfunc init() { os.Exit(0) }\n"
	)
	for _, tc := range []struct {
		name  string
		files map[string]string
		fails bool
	}{
		{"both pass", map[string]string{"cmd/kode/gates_test.go": gates}, false},
		{"the binary exits first", map[string]string{"cmd/kode/gates_test.go": gates, "cmd/kode/exit_test.go": exits}, true},
		{"one gate is gone", map[string]string{"cmd/kode/gates_test.go": strings.Split(gates, "func TestQuality")[0]}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.files["go.mod"] = goMod
			out, err := makeIn(t, writeTree(t, tc.files), "test")
			if (err != nil) != tc.fails {
				t.Fatalf("make test = %v, want failure = %v\n%s", err, tc.fails, out)
			}
		})
	}
}
