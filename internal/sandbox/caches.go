package sandbox

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// ownCaches are places in the home directory that package managers and linters
// cannot work without writing to. A sandboxed command gets one of the project
// instead: writing to the user's own, it could poison what the user runs outside
// kode.
var ownCaches = [][2]string{
	{"GOCACHE", "go-build"},
	{"GOLANGCI_LINT_CACHE", "golangci-lint"},
	// A compiler that is called through ccache compiles nothing when that may not write.
	{"CCACHE_DIR", "ccache"},
	{"npm_config_cache", "npm"},
	{"YARN_GLOBAL_FOLDER", "yarn"},
	{"DENO_DIR", "deno"},
	{"UV_CACHE_DIR", "uv"},
	{"UV_TOOL_DIR", "uv-tools"},
	{"UV_TOOL_BIN_DIR", "uv-bin"},
	{"UV_PYTHON_BIN_DIR", "uv-bin"},
	{"PIP_CACHE_DIR", "pip"},
	{"PIPENV_CACHE_DIR", "pipenv"},
	{"PDM_CACHE_DIR", "pdm"},
	{"PDM_LOG_DIR", "pdm-log"},
	// Poetry, Pipenv, tox and pre-commit make their environments with virtualenv. It asks the
	// system whether it may write to its own place, which does not know of the sandbox.
	{"VIRTUALENV_OVERRIDE_APP_DATA", "virtualenv"},
	// pipx does nothing at all without its log, and pre-commit without its database.
	{"PIPX_HOME", "pipx"},
	{"PIPX_BIN_DIR", "pipx-bin"},
	{"PIPX_MAN_DIR", "pipx-man"},
	{"PRE_COMMIT_HOME", "pre-commit"},
	{"MPLCONFIGDIR", "matplotlib"},
	{"TEXMFVAR", "texmf-var"}, // without it LuaLaTeX loads no font
	// IPython, and jupyter when it looks for what to take over from there, end at once when
	// they cannot write; a kernel keeps its connection in the last one.
	{"IPYTHONDIR", "ipython"},
	{jupyterConfig, "jupyter"},
	{"JUPYTER_RUNTIME_DIR", "jupyter-run"},
	// Chrome ends at once when it finds no place for reports of its crashes.
	{"BREAKPAD_DUMP_LOCATION", "chrome-crashes"},
}

const jupyterConfig = "JUPYTER_CONFIG_DIR"

// jupyterSettings have jupyter read the configuration of the user beside that of the project,
// which is in tmpDir. Where a command without network may have unix sockets of its own there,
// kernels are to use these in place of ports.
func jupyterSettings(env []string, root *os.Root, tmpDir string) []string {
	users := cmp.Or(EnvValue(env, jupyterConfig), filepath.Join(EnvValue(env, "HOME"), ".jupyter"))
	if more := EnvValue(env, "JUPYTER_CONFIG_PATH"); more != "" {
		users += string(filepath.ListSeparator) + more
	}
	const file = "jupyter/jupyter_config.json"
	if _, err := root.Lstat(file); err != nil && ownUnixSockets() && root.MkdirAll(filepath.Dir(file), 0o700) == nil {
		config, _ := json.Marshal(map[string]any{"KernelManager": map[string]string{"transport": "ipc", "ip": filepath.Join(tmpDir, "kernel")}})
		_ = root.WriteFile(file, config, 0o600) // without it a kernel needs the network
	}
	return []string{"JUPYTER_CONFIG_PATH=" + users}
}

// moduleHome is where a tool keeps the modules that it has downloaded. Reading the
// user's own is enough until a new module is needed, so a project gets one only
// when a download was refused (GiveModuleHome).
type moduleHome struct {
	name    string                                             // in the temporary directory of the project
	refused *regexp.Regexp                                     // what the tool prints when it may not write
	links   func(env []string) map[string][]string             // what of the user's it finds there, by the directory below name; nil for nothing
	use     func(env []string, dir string) (settings []string) // makes the tool keep modules in dir
	empty   string                                             // a file that has to be there, if any
	online  *regexp.Regexp                                     // what else it prints then; without network it is true
}

var moduleHomes = []moduleHome{
	{
		name:    "go",
		refused: regexp.MustCompile(`(?:/pkg/(?:mod|sumdb)/|/cache/download/|could not create module cache: )[^\n]*: (?:operation not permitted|permission denied)`),
		links:   goLinks,
		use:     useGoModules,
	},
	{
		name:    "cargo",
		refused: regexp.MustCompile("/(?:registry|git)/[^\n]*`\\s+Caused by:\\s+(?:Operation not permitted|Permission denied)"),
		links: func(env []string) map[string][]string {
			home := cmp.Or(EnvValue(env, "CARGO_HOME"), filepath.Join(EnvValue(env, "HOME"), ".cargo"))
			return map[string][]string{".": {filepath.Join(home, "config.toml"), filepath.Join(home, "config")}}
		},
		use: func(_ []string, dir string) []string { return []string{"CARGO_HOME=" + dir} },
	},
	downloads("ms-playwright", "PLAYWRIGHT_BROWSERS_PATH", "."),
	downloads("puppeteer", "PUPPETEER_CACHE_DIR", ".", "chrome", "chrome-headless-shell"),
	downloads("huggingface", "HF_HOME", "hub"), // its other files hold the user's token
	downloads("torch", "TORCH_HOME", "hub", "hub/checkpoints"),
	downloads("node/corepack", "COREPACK_HOME", "v1", "v1/pnpm", "v1/yarn"),
	{
		// Bundler writes into its home directory before all else, and then where the gems of the user are.
		name:    "bundle",
		refused: regexp.MustCompile(`Bundler::PermissionError|(?:Permission denied|Operation not permitted) @ [^\n]*/\.bundle\b`),
		use: func(env []string, dir string) []string {
			config := cmp.Or(EnvValue(env, "BUNDLE_USER_CONFIG"), filepath.Join(cmp.Or(EnvValue(env, "BUNDLE_USER_HOME"), filepath.Join(EnvValue(env, "HOME"), ".bundle")), "config"))
			return []string{"BUNDLE_USER_HOME=" + dir, "BUNDLE_USER_CONFIG=" + config, "BUNDLE_PATH=" + filepath.Join(dir, "gems")}
		},
	},
	{
		// Maven ends at once when it cannot read the settings of the user, which the sandbox hides
		// as they hold passwords. It finds both those and its repository from user.home.
		name:    "maven",
		refused: regexp.MustCompile(`Non-readable settings |Could not create local repository at |/\.m2/repository/[^\n]*(?:Permission denied|Operation not permitted|AccessDenied)|AccessDeniedException: [^\n]*/\.m2/repository/`),
		use: func(env []string, dir string) []string {
			theirs := filepath.Join(EnvValue(env, "HOME"), ".m2", "repository")
			variable, quote := "MAVEN_OPTS", ""
			if strings.ContainsAny(dir+theirs, " \t") { // mvn splits that one at each blank, and knows no quotes
				variable, quote = javaOptions, `"`
			}
			return []string{variable + "=" + strings.TrimSpace(EnvValue(env, variable)+" -Duser.home="+quote+dir+quote+" -Dmaven.repo.local.tail="+quote+theirs+quote+" -Dmaven.repo.local.tail.ignoreAvailability=true")}
		},
	},
	{
		// Gradle unpacks a library into its home first, and blames that library.
		name:    "gradle",
		refused: regexp.MustCompile(`Could not initialize native services|/\.gradle/[^\n]*(?:Permission denied|Operation not permitted)`),
		links:   gradleLinks,
		use: func(env []string, dir string) []string {
			settings := []string{"GRADLE_USER_HOME=" + dir}
			have := filepath.Join(gradleHome(env), "caches")
			if _, err := os.Stat(filepath.Join(have, "modules-2")); err == nil {
				settings = append(settings, "GRADLE_RO_DEP_CACHE="+have)
			}
			return settings
		},
	},
	{
		name:    "dotnet",
		refused: regexp.MustCompile(`Access to the path '[^'\n]*/(?:\.dotnet|\.nuget|\.templateengine|\.local/share/NuGet)\b[^'\n]*' is denied`),
		links: func(env []string) map[string][]string {
			return map[string][]string{".nuget/NuGet": {filepath.Join(EnvValue(env, "HOME"), ".nuget", "NuGet", "NuGet.Config")}}
		},
		use: func(env []string, dir string) []string {
			settings := []string{"DOTNET_CLI_HOME=" + dir}
			have := filepath.Join(EnvValue(env, "HOME"), ".nuget", "packages")
			if _, err := os.Stat(have); err == nil {
				settings = append(settings, "NUGET_FALLBACK_PACKAGES="+have)
			}
			return settings
		},
		// It begins with a migration of NuGet else, which locks a file in /tmp, whatever TMPDIR says.
		empty: ".local/share/NuGet/Migrations/1",
	},
	// The environments that the user has made with Poetry and Pipenv, and the Pythons of uv, run
	// from there as they are. Once something has to be installed the project gets its own; uv
	// writes even into one that it finds over a link.
	poetryHome(),
	downloads("share/virtualenvs", "WORKON_HOME"),
	downloads("share/uv/python", "UV_PYTHON_INSTALL_DIR"),
}

func gradleHome(env []string) string {
	return cmp.Or(EnvValue(env, "GRADLE_USER_HOME"), filepath.Join(EnvValue(env, "HOME"), ".gradle"))
}

// gradleLinks are the settings of the user, and the versions of Gradle and Java that it has
// downloaded for them. Each version has a lock beside it, which Gradle has to write.
func gradleLinks(env []string) map[string][]string {
	home := gradleHome(env)
	links := map[string][]string{}
	for _, name := range []string{"gradle.properties", "init.gradle", "init.gradle.kts", "init.d", "jdks/*", "wrapper/dists/*/*/*"} {
		found, _ := filepath.Glob(filepath.Join(home, filepath.FromSlash(name)))
		for _, file := range found {
			if dir, err := filepath.Rel(home, filepath.Dir(file)); err == nil && filepath.Ext(file) != ".lck" {
				links[dir] = append(links[dir], file)
			}
		}
	}
	return links
}

// poetryHome is the cache of Poetry, which takes one that it may not write for a network that
// is down, and says only that.
func poetryHome() moduleHome {
	home := downloads("pypoetry", "POETRY_CACHE_DIR", "virtualenvs") // what the user has made runs on from there
	home.online = regexp.MustCompile(`All attempts to connect to \S+ failed\.?\s+Probable Causes`)
	return home
}

// downloads is the cache of a tool that fetches browsers or models. The variable names
// its directory, called name by default; what the user has in the directories in is found
// in the new one too.
func downloads(name, variable string, in ...string) moduleHome {
	const no = `(?:permission ?(?:denied|error)|operation not permitted)`
	return moduleHome{
		name:    strings.ReplaceAll(name, "/", "-"),
		refused: regexp.MustCompile(`(?i)` + no + `[^\n]*/` + name + `\b|/` + name + `\b[^\n]*` + no),
		links: func(env []string) map[string][]string {
			home, found := EnvValue(env, "HOME"), map[string][]string{}
			places := []string{EnvValue(env, variable)}
			for _, dir := range []string{".cache", ".local", "Library/Caches"} {
				places = append(places, filepath.Join(home, filepath.FromSlash(dir), filepath.FromSlash(name)))
			}
			for _, dir := range in {
				for _, place := range places {
					if place == "" {
						continue
					}
					entries, _ := filepath.Glob(filepath.Join(place, dir, "*"))
					found[dir] = append(found[dir], slices.DeleteFunc(entries, func(e string) bool {
						rel, _ := filepath.Rel(place, e)
						// A directory of its own there, and what is hidden: locks, which it has to write.
						return slices.Contains(in, rel) || strings.HasPrefix(filepath.Base(e), ".")
					})...)
				}
			}
			return found
		},
		use: func(_ []string, dir string) []string { return []string{variable + "=" + dir} },
	}
}

// useGoModules takes the modules that the user has from their cache, which needs
// no network, and only others from where the user gets them.
func useGoModules(env []string, dir string) []string {
	have := goModules(env)
	from := cmp.Or(GoSetting(env, "GOPROXY"), "https://proxy.golang.org,direct")
	settings := []string{"GOPATH=" + dir, "GOMODCACHE=" + filepath.Join(dir, "pkg", "mod")}
	if GoSetting(env, "GOPRIVATE")+GoSetting(env, "GONOPROXY") != "" {
		// The names of private modules are for no proxy but the cache of the user.
		from, settings = "direct", append(settings, "GONOPROXY=none")
	}
	return append(settings, "GOPROXY=file://"+filepath.ToSlash(filepath.Join(have, "cache", "download"))+","+from)
}

// goLinks are the programs of the user and the versions of Go that they have
// downloaded: the go command keeps no archive of those, so useGoModules would
// not find them.
func goLinks(env []string) map[string][]string {
	const versions = "cache/download/golang.org/toolchain/@v"
	unpacked, _ := filepath.Glob(filepath.Join(goModules(env), "golang.org", "toolchain@*"))
	sums, _ := filepath.Glob(filepath.Join(goModules(env), filepath.FromSlash(versions), "*.ziphash"))
	return map[string][]string{
		".":                   {filepath.Join(goPath(env), "bin")},
		"pkg/mod/golang.org":  unpacked,
		"pkg/mod/" + versions: sums,
	}
}

func goModules(env []string) string {
	return cmp.Or(GoSetting(env, "GOMODCACHE"), filepath.Join(goPath(env), "pkg", "mod"))
}

func goPath(env []string) string {
	first, _, _ := strings.Cut(GoSetting(env, "GOPATH"), string(filepath.ListSeparator))
	return cmp.Or(first, filepath.Join(EnvValue(env, "HOME"), "go"))
}

// cacheWarning is what the go command says when it goes on without its cache.
var cacheWarning = regexp.MustCompile(`(?m)^go: writing .*$`)

// GiveModuleHome reports whether output is that of a command that failed because
// it may not write to the user's cache of modules, and gives the project, whose
// commands have env, a cache of its own. The command, which ran with policy, has to run again.
func GiveModuleHome(output string, policy *Policy, env []string) bool {
	root, err := os.OpenRoot(policy.ProjectTmpDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	given := false
	output = cacheWarning.ReplaceAllString(output, "")
	for _, home := range moduleHomes {
		refused := home.refused.MatchString(output) || policy.AllowNetwork && home.online != nil && home.online.MatchString(output)
		if !refused || root.Mkdir(home.name, 0o700) != nil {
			continue // one that is there already does not help
		}
		given = true
		if home.empty != "" {
			file := filepath.Join(home.name, filepath.FromSlash(home.empty))
			_ = errors.Join(root.MkdirAll(filepath.Dir(file), 0o700), root.WriteFile(file, nil, 0o600)) // without it the tool says what it wanted
		}
		if home.links == nil {
			continue
		}
		for dir, links := range home.links(env) {
			dir = filepath.Join(home.name, filepath.FromSlash(dir))
			for _, link := range links {
				if _, err := os.Stat(link); err == nil && root.MkdirAll(dir, 0o700) == nil {
					_ = root.Symlink(link, filepath.Join(dir, filepath.Base(link)))
				}
			}
		}
	}
	return given
}

// Java does not know TMPDIR: on Linux it takes /tmp, on macOS the directory of the user. It can be
// told in javaOptions, and says so on stderr at each start, which breaks a test that wants nothing
// there. So a project gets that only when a temporary file was refused: javaTmp is there then.
const (
	javaOptions = "JAVA_TOOL_OPTIONS"
	javaTmp     = "java-tmp"
)

var javaTmpRefused = regexp.MustCompile(`(?:AccessDeniedException: |» AccessDenied )(?:/private)?(?:/tmp|/var/folders/[^/\s]+/[^/\s]+/T)/[^/\s:]+(?:[\s:]|$)|Failed to create default temp directory|` +
	`(?:Permission denied|Operation not permitted)[^\n]*(?:\n\s+at [^\n]*){0,8}\bcreateTemp`)

// GiveJavaTmp reports whether output is that of a program in Java that may not write its temporary
// files, and has the commands of the project tell Java of its temporary directory from then on.
func GiveJavaTmp(output, projectTmpDir string) bool {
	return javaTmpRefused.MatchString(output) && os.Mkdir(filepath.Join(projectTmpDir, javaTmp), 0o700) == nil
}

// cacheSettings makes a command with env use the caches in tmpDir. A cache in use
// is marked, so that the sweep of old temporary files leaves it.
func cacheSettings(env []string, tmpDir string) ([]string, error) {
	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	now := time.Now()
	var settings []string
	for _, c := range ownCaches {
		_ = root.Chtimes(c[1], now, now)
		settings = append(settings, c[0]+"="+filepath.Join(tmpDir, c[1]))
	}
	settings = append(settings, jupyterSettings(env, root, tmpDir)...)
	if root.Chtimes(javaTmp, now, now) == nil {
		settings = append(settings, javaOptions+"="+strings.TrimSpace(EnvValue(env, javaOptions)+` -Djava.io.tmpdir="`+tmpDir+`"`))
	}
	for _, home := range moduleHomes {
		if root.Chtimes(home.name, now, now) == nil {
			settings = append(settings, home.use(slices.Concat(env, settings), filepath.Join(tmpDir, home.name))...)
		}
	}
	return settings, nil
}

// withSettings is env with settings in the place of what it says about them. Each name is there
// once, as the C library takes the first of several and EnvValue the last.
func withSettings(env, settings []string) []string {
	all := slices.Concat(env, settings)
	var out []string
	for i, kv := range all {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(all[i+1:], func(later string) bool { return strings.HasPrefix(later, name+"=") }) {
			out = append(out, kv)
		}
	}
	return out
}

// EnvValue is the value of a variable in env, "" when it is not there.
func EnvValue(env []string, name string) (value string) {
	for _, kv := range env {
		if v, found := strings.CutPrefix(kv, name+"="); found {
			value = v // the last one counts
		}
	}
	return value
}

// GoSetting is the value of a setting of the go command: from env, or as stored
// with "go env -w", which a variable replaces.
func GoSetting(env []string, name string) string {
	if value := EnvValue(env, name); value != "" {
		return value
	}
	file := EnvValue(env, "GOENV")
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return ""
		}
		file = filepath.Join(dir, "go", "env")
	}
	raw, err := config.ReadRegularFile(file) // GOENV=off names none
	if err != nil {
		return ""
	}
	return EnvValue(strings.Split(string(raw), "\n"), name)
}
