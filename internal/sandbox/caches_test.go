package sandbox_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// envIn is the environment of a sandboxed command whose own is env.
func envIn(t *testing.T, tmp string, env ...string) []string {
	t.Helper()
	spec, err := sandbox.WrapForSeatbelt("/usr/bin/sandbox-exec", procgroup.Spec{Path: "true", Env: env},
		sandbox.Policy{WorktreeRoot: t.TempDir(), ProjectTmpDir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	return spec.Env
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCachesOfTheProject(t *testing.T) {
	t.Parallel()
	tmp := realTempDir(t)
	old := time.Now().Add(-240 * time.Hour)
	npm := filepath.Join(tmp, "npm")
	if err := os.Mkdir(npm, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(npm, old, old); err != nil {
		t.Fatal(err)
	}
	env := envIn(t, tmp, "npm_config_cache=/home/u/.npm", "HOME=/home/u", "GOENV=off")
	for _, want := range []string{"npm_config_fetch_retries=0", "npm_config_cache=" + npm, "UV_CACHE_DIR=" + filepath.Join(tmp, "uv"), "BREAKPAD_DUMP_LOCATION=" + filepath.Join(tmp, "chrome-crashes"), "PRE_COMMIT_HOME=" + filepath.Join(tmp, "pre-commit"), "HOME=/home/u"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s is missing in %q", want, env)
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "GOPATH=") || strings.HasPrefix(kv, "CARGO_HOME=") || strings.HasPrefix(kv, "JAVA_TOOL_OPTIONS=") || kv == "npm_config_cache=/home/u/.npm" {
			t.Errorf("unexpected %s", kv)
		}
	}
	if info, err := os.Stat(npm); err != nil || time.Since(info.ModTime()) > time.Hour {
		t.Errorf("a cache in use still looks old: %v %v", info, err)
	}
}

const toolchainSum = "go/pkg/mod/cache/download/golang.org/toolchain/@v/v0.0.1-go1.99.ziphash"

// homeWithModules is a home directory in which tools have downloaded something before.
func homeWithModules(t *testing.T) string {
	t.Helper()
	home := realTempDir(t)
	for _, dir := range []string{".cache/ms-playwright/chromium-1", "Library/Caches/puppeteer/chrome/mac-1", ".cache/huggingface/hub/models--a--b",
		".cache/node/corepack/v1/pnpm/9.0.0", ".cache/huggingface/hub/.locks", ".cache/pypoetry/virtualenvs/app-py3.12",
		".gradle/caches/modules-2", ".gradle/wrapper/dists/gradle-8-bin/1a/gradle-8", ".gradle/jdks/17", ".nuget/packages", "go/bin", ".cargo", "go/pkg/mod/golang.org/toolchain@v0.0.1-go1.99", filepath.Dir(toolchainSum)} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".cargo", "config.toml"), []byte("[net]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{toolchainSum, ".cache/huggingface/token"} {
		if err := os.WriteFile(filepath.Join(home, file), []byte("h1:x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// Jupyter writes into the home directory before it runs anything. It gets places of its own,
// and still reads what the user has configured.
func TestJupyterWritesIntoTheProjectOnly(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ env, want []string }{
		"as it comes":       {[]string{"HOME=/home/u"}, []string{"JUPYTER_CONFIG_PATH=/home/u/.jupyter"}},
		"with other places": {[]string{"HOME=/home/u", "JUPYTER_CONFIG_DIR=/etc/j", "JUPYTER_CONFIG_PATH=/opt/a:/opt/b"}, []string{"JUPYTER_CONFIG_PATH=/etc/j:/opt/a:/opt/b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := realTempDir(t)
			for range 2 { // the second command finds what the first one has made
				env := envIn(t, tmp, tc.env...)
				for _, want := range append(tc.want, "IPYTHONDIR="+filepath.Join(tmp, "ipython"), "JUPYTER_CONFIG_DIR="+filepath.Join(tmp, "jupyter"), "JUPYTER_RUNTIME_DIR="+filepath.Join(tmp, "jupyter-run")) {
					if !slices.Contains(env, want) {
						t.Errorf("%s is missing in %q", want, env)
					}
				}
				if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "JUPYTER_DATA_DIR=") }) {
					t.Error("the kernels of the user are not found in another data directory")
				}
			}
			config, err := os.ReadFile(filepath.Join(tmp, "jupyter", "jupyter_config.json"))
			if want := `{"KernelManager":{"ip":"` + filepath.Join(tmp, "kernel") + `","transport":"ipc"}}`; sandbox.OwnUnixSockets() != (string(config) == want) {
				t.Errorf("a kernel is configured with %s (%v), want %s only where a command may have such sockets", config, err, want)
			}
		})
	}
}

func TestTokenOfTheUserIsNotLinked(t *testing.T) {
	t.Parallel()
	home, tmp := homeWithModules(t), realTempDir(t)
	if !sandbox.GiveModuleHome("PermissionError at /home/u/.cache/huggingface/hub when downloading a/b", online(tmp), []string{"HOME=" + home}) {
		t.Fatal("no cache for the project")
	}
	if entries, err := os.ReadDir(filepath.Join(tmp, "huggingface")); err != nil || len(entries) != 1 || entries[0].Name() != "hub" {
		t.Errorf("the project got %v, %v", entries, err)
	}
}

func online(tmp string) *sandbox.Policy {
	return &sandbox.Policy{ProjectTmpDir: tmp, AllowNetwork: true}
}

// Poetry says the same when there is no network, and a test of the project may say half of it. A
// cache of its own would hide the environment that the user has made with Poetry.
func TestPoetryGetsACacheOnlyForTheSandbox(t *testing.T) {
	t.Parallel()
	const down = "All attempts to connect to pypi.org failed.\n\nProbable Causes:\n    - the server is not responding"
	tmp := realTempDir(t)
	if sandbox.GiveModuleHome(down, &sandbox.Policy{ProjectTmpDir: tmp}, nil) {
		t.Error("given without network")
	}
	if sandbox.GiveModuleHome("E  ConnectionError: All attempts to connect to api.example.com failed\n1 failed", online(tmp), nil) {
		t.Error("given for a test that says so")
	}
	if !sandbox.GiveModuleHome(down, online(tmp), nil) {
		t.Error("not given where the network is there")
	}
}

// Java says on stderr that it was told something, so it is told nothing until it has to be.
func TestJavaIsToldOfTheTmpDirOnceItNeedsIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		output string
		given  bool
	}{
		"Files.createTempFile": {"Exception in thread \"main\" java.nio.file.AccessDeniedException: /tmp/a123.tmp", true},
		"on macOS":             {"java.nio.file.AccessDeniedException: /var/folders/x1/y/T/junit-5", true},
		"File.createTempFile":  {"java.io.IOException: Permission denied\n\tat java.base/java.io.UnixFileSystem.createFileExclusively0(Native Method)\n\tat java.base/java.io.File.createTempFile(File.java:2170)", true},
		"Surefire":             {"[ERROR]   AppTest.writes:12 » AccessDenied /tmp/junit-7", true},
		"a file of its own":    {"java.nio.file.AccessDeniedException: /etc/app.conf", false},
		"a project in /tmp":    {"java.nio.file.AccessDeniedException: /tmp/home/.sbt/boot.lock", false},
		"another program":      {"cp: /tmp/x: Permission denied", false},
	} {
		tmp := realTempDir(t)
		if got := sandbox.GiveJavaTmp(tc.output, tmp); got != tc.given {
			t.Errorf("%s: given = %v", name, got)
		}
		if sandbox.GiveJavaTmp(tc.output, tmp) {
			t.Errorf("%s: given twice", name)
		}
		if got := slices.Contains(envIn(t, tmp, "JAVA_TOOL_OPTIONS=-Xmx1g"), `JAVA_TOOL_OPTIONS=-Xmx1g -Djava.io.tmpdir="`+tmp+`"`); got != tc.given {
			t.Errorf("%s: told = %v", name, got)
		}
	}
}

// mvn splits MAVEN_OPTS at each blank, also in quotes; Java reads the quotes of its own variable.
func TestMavenWithABlankInTheHome(t *testing.T) {
	t.Parallel()
	tmp := realTempDir(t)
	if !sandbox.GiveModuleHome("[FATAL] Non-readable settings /x/settings.xml", online(tmp), nil) || !sandbox.GiveJavaTmp("AccessDeniedException: /tmp/a", tmp) {
		t.Fatal("nothing given")
	}
	env := envIn(t, tmp, "HOME=/home/Jane Doe", "MAVEN_OPTS=-Xmx1g")
	told := `-Djava.io.tmpdir="` + tmp + `" -Duser.home="` + tmp + `/maven" -Dmaven.repo.local.tail="/home/Jane Doe/.m2/repository" -Dmaven.repo.local.tail.ignoreAvailability=true`
	if got := sandbox.EnvValue(env, "JAVA_TOOL_OPTIONS"); got != told || sandbox.EnvValue(env, "MAVEN_OPTS") != "-Xmx1g" {
		t.Errorf("Java is told %q, and mvn %q", got, sandbox.EnvValue(env, "MAVEN_OPTS"))
	}
	if n := strings.Count(strings.Join(env, "\n"), "JAVA_TOOL_OPTIONS="); n != 1 {
		t.Errorf("it is told %d times, and would hear the first", n)
	}
}

func TestGiveModuleHome(t *testing.T) {
	t.Parallel()
	const (
		goRefused    = "go: x imports\n\tgithub.com/a/b: mkdir /home/u/go/pkg/mod/cache/download/github.com/a: permission denied"
		goSum        = "verifying module: open /home/u/go/pkg/sumdb/sum.golang.org/latest: operation not permitted"
		cargoRefused = "error: failed to open `/home/u/.cargo/registry/cache/index/x-1.crate`\n\nCaused by:\n  Permission denied (os error 13)"
	)
	home := homeWithModules(t)
	const proxy = "/go/pkg/mod/cache/download,"
	for name, tc := range map[string]struct {
		output string
		env    []string
		want   []string // settings, where TMP and HOME stand for the directories
		links  []string
	}{
		"go":     {output: goRefused, want: []string{"GOPATH=TMP/go", "GOMODCACHE=TMP/go/pkg/mod", "GOPROXY=file://HOME" + proxy + "https://proxy.golang.org,direct"}, links: []string{"go/bin", "go/pkg/mod/golang.org/toolchain@v0.0.1-go1.99", toolchainSum}},
		"go sum": {output: goSum, env: []string{"GOPROXY=https://corp.example"}, want: []string{"GOPROXY=file://HOME" + proxy + "https://corp.example"}},
		"private modules": {output: goRefused, env: []string{"GOPRIVATE=corp.example/*"},
			want: []string{"GONOPROXY=none", "GOPROXY=file://HOME" + proxy + "direct"}},
		"cargo": {output: cargoRefused, want: []string{"CARGO_HOME=TMP/cargo"}, links: []string{"cargo/config.toml"}},
		"playwright": {output: "Error: EACCES: permission denied, mkdir '/home/u/.cache/ms-playwright/chromium-1'",
			want: []string{"PLAYWRIGHT_BROWSERS_PATH=TMP/ms-playwright"}, links: []string{"ms-playwright/chromium-1"}},
		"puppeteer": {output: "[Error: EPERM: operation not permitted, mkdir '/Users/me/Library/Caches/puppeteer/chrome']",
			want: []string{"PUPPETEER_CACHE_DIR=TMP/puppeteer"}, links: []string{"puppeteer/chrome/mac-1"}},
		"hugging face": {output: "OSError: PermissionError at /home/u/.cache/huggingface/hub when downloading a/b",
			want: []string{"HF_HOME=TMP/huggingface"}, links: []string{"huggingface/hub/models--a--b"}},
		"bundler": {output: "Errno::EACCES: Permission denied @ dir_s_mkdir - /home/u/.bundle/cache/compact_index",
			want: []string{"BUNDLE_USER_HOME=TMP/bundle", "BUNDLE_PATH=TMP/bundle/gems", "BUNDLE_USER_CONFIG=HOME/.bundle/config"}},
		"gradle": {output: "> Could not initialize native services.\n   > Failed to load native library 'libnative-platform.so' for Linux amd64.",
			want: []string{"GRADLE_USER_HOME=TMP/gradle", "GRADLE_RO_DEP_CACHE=HOME/.gradle/caches"}, links: []string{"gradle/wrapper/dists/gradle-8-bin/1a/gradle-8", "gradle/jdks/17"}},
		"the wrapper of gradle": {output: "Exception in thread \"main\" java.io.FileNotFoundException: /home/u/.gradle/wrapper/dists/gradle-8-bin/1a/gradle-8-bin.zip.lck (Permission denied)", want: []string{}},
		"maven": {output: "[ERROR] Could not create local repository at /home/u/.m2/repository -> [Help 1]", env: []string{"MAVEN_OPTS=-Xmx1g"},
			want: []string{"MAVEN_OPTS=-Xmx1g -Duser.home=TMP/maven -Dmaven.repo.local.tail=HOME/.m2/repository -Dmaven.repo.local.tail.ignoreAvailability=true"}},
		"the settings of maven": {output: "[FATAL] Non-readable settings /home/u/.m2/settings.xml: /home/u/.m2/settings.xml (Permission denied)", want: []string{}},
		".NET": {output: "System.UnauthorizedAccessException: Access to the path '/home/u/.dotnet' is denied.",
			want: []string{"DOTNET_CLI_HOME=TMP/dotnet", "NUGET_FALLBACK_PACKAGES=HOME/.nuget/packages"}, links: []string{"dotnet/.local/share/NuGet/Migrations/1"}},
		"corepack": {output: "Error: EACCES: permission denied, mkdir '/home/u/.cache/node/corepack/v1'",
			want: []string{"COREPACK_HOME=TMP/node-corepack"}, links: []string{"node-corepack/v1/pnpm/9.0.0"}},
		"poetry": {output: "All attempts to connect to pypi.org failed.\n\nProbable Causes:\n    - the server is not responding",
			want: []string{"POETRY_CACHE_DIR=TMP/pypoetry"}, links: []string{"pypoetry/virtualenvs/app-py3.12"}},
		"pipenv": {output: "PermissionError: [Errno 13] Permission denied: '/home/u/.local/share/virtualenvs'",
			want: []string{"WORKON_HOME=TMP/share-virtualenvs"}},
		"a Python of uv": {output: "error: failed to create directory `/home/u/.local/share/uv/python`: Permission denied (os error 13)",
			want: []string{"UV_PYTHON_INSTALL_DIR=TMP/share-uv-python"}},
		"torch":              {output: "PermissionError: [Errno 13] Permission denied: '/home/u/.cache/torch'", want: []string{"TORCH_HOME=TMP/torch"}},
		"a warning of go":    {output: "go: writing stat cache: open /home/u/go/pkg/mod/cache/download/x/@v/v0.info1.tmp: operation not permitted"},
		"a failing test":     {output: "open /home/u/go/pkg/mod/x: no such file or directory\nFAIL"},
		"a warning of cargo": {output: "warning: failed to write cache, path: /home/u/.cargo/registry/index/x, error: Permission denied (os error 13)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp := realTempDir(t)
			env := append([]string{"HOME=" + home, "GOENV=off"}, tc.env...)
			if got := sandbox.GiveModuleHome(tc.output, online(tmp), env); got != (tc.want != nil) {
				t.Fatalf("given = %v", got)
			}
			if sandbox.GiveModuleHome(tc.output, online(tmp), env) {
				t.Error("given twice: the command would be repeated for ever")
			}
			got := envIn(t, tmp, env...)
			for _, want := range tc.want {
				if want = strings.NewReplacer("TMP", tmp, "HOME/", home+"/").Replace(want); !slices.Contains(got, want) {
					t.Errorf("%s is missing in %q", want, got)
				}
			}
			if locks, _ := filepath.Glob(filepath.Join(tmp, "huggingface", "hub", ".locks")); len(locks) > 0 {
				t.Errorf("%q cannot be written", locks)
			}
			for _, link := range tc.links {
				if _, err := os.Stat(filepath.Join(tmp, link)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	if sandbox.GiveModuleHome(goRefused, online(filepath.Join(home, "none")), nil) {
		t.Error("given without a place for it")
	}
}
