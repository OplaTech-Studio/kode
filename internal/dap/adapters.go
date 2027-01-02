package dap

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// AdapterSpec defines a language's DAP adapter executable and launch contract.
type AdapterSpec struct {
	Language   string
	Name       string
	Binary     string
	Extensions []string
	Transport  TransportKind
	Args       []string
	// AddrArg is the argument that names the Unix socket, for the socket transports.
	AddrArg   func(sockPath string) string
	AdapterID string
	// EvalContext is the evaluate context for debug_eval, "repl" when empty.
	EvalContext string
	// ChildSession says that the adapter debugs the program in a second session
	// it asks for with startDebugging, and the first only starts it.
	ChildSession bool
	// HoldsExitBack says that the exited event may never come, so the adapter
	// has to be asked (see Client.heldBackExit).
	HoldsExitBack bool
	// Builds says that the adapter compiles the program when it is asked to launch it.
	Builds bool
	// PlacesLate says that the adapter places a breakpoint only once the program has
	// loaded the code of it.
	PlacesLate bool
	// Commands are the shell commands a launch amounts to besides the adapter
	// itself, for the permission rules. It may be nil.
	Commands        func(mode, slashRel string) [][]string
	BuildLaunchArgs func(target LaunchTarget) (map[string]any, error)
	// AttachArgs asks for a running process, paused at once. It is nil for an
	// adapter that attaches to none.
	AttachArgs func(pid int) map[string]any
}

// LaunchTarget describes the workspace-confined target to launch under a DAP adapter.
type LaunchTarget struct {
	Mode       string   // "debug" (program) or "test" (test package/file)
	TargetPath string   // workspace-relative path (or ".")
	Args       []string // target program/test CLI flags or arguments
	Worktree   string   // canonical worktree root
	Binary     string   // where to compile the target to, for an adapter that does
}

func (t LaunchTarget) absPath() string {
	return filepath.Join(t.Worktree, filepath.FromSlash(t.TargetPath))
}

// runDebugpyAdapter does what python3 -m debugpy.adapter does, but never takes
// the module from the repository, which is the working directory.
const runDebugpyAdapter = `import os, sys
here = os.path.realpath(os.getcwd())
sys.path[:] = [p for p in sys.path if os.path.isabs(p) and os.path.commonpath([here, os.path.realpath(p)]) != here]
import runpy
runpy.run_module("debugpy.adapter", run_name="__main__", alter_sys=True)`

// DefaultAdapters returns the built-in debug adapter catalog. When several debug
// the same files, the first that is installed is used.
func DefaultAdapters() []AdapterSpec {
	debugpy := debugpyAdapterSpec()
	module := debugpy
	module.Binary, module.Args = "python3", []string{"-c", runDebugpyAdapter}
	jsDebug := jsDebugAdapterSpec()
	jsDebugShort := jsDebug
	jsDebugShort.Binary = "js-debug"
	return []AdapterSpec{delveAdapterSpec(), debugpy, module, jsDebug, jsDebugShort, lldbAdapterSpec()}
}

func delveAdapterSpec() AdapterSpec {
	return AdapterSpec{
		Language:   "go",
		Name:       "dlv",
		Binary:     "dlv",
		Extensions: []string{".go"},
		Transport:  TransportUnixClient,
		Args:       []string{"dap"},
		AddrArg: func(sockPath string) string {
			return "--client-addr=unix:" + sockPath
		},
		AdapterID:     "dlv",
		HoldsExitBack: true,
		Builds:        true,
		Commands: func(mode, slashRel string) [][]string {
			if mode == "test" {
				return [][]string{{"go", "test", slashRel}}
			}
			return [][]string{{"go", "build", slashRel}, {"go", "run", slashRel}}
		},
		BuildLaunchArgs: func(target LaunchTarget) (map[string]any, error) {
			mode := target.Mode
			if mode != "debug" && mode != "test" {
				return nil, fmt.Errorf("unsupported Go debug launch mode %q", mode)
			}
			prog := dotRelativeTarget(target.TargetPath)
			launch := map[string]any{
				"request": "launch",
				"mode":    mode,
				"program": prog,
				"cwd":     target.Worktree,
				// The sandbox keeps .git read-only, so VCS stamping (which runs
				// git and may refresh the index) cannot work there.
				"buildFlags": "-buildvcs=false",
				// Without this the program writes to dlv's own stdout and
				// stderr, which nothing shows; "remote" sends output events.
				"outputMode": "remote",
				"output":     target.Binary,
			}
			if len(target.Args) > 0 {
				launch["args"] = target.goArgs()
			}
			return launch, nil
		},
		AttachArgs: func(pid int) map[string]any {
			return map[string]any{"mode": "local", "processId": pid, "stopOnEntry": true}
		},
	}
}

// goTestFlags are the flags of go test that a test binary has with "test." before the name.
var goTestFlags = strings.Fields("bench benchmem benchtime blockprofile count cpu cpuprofile failfast fullpath fuzz fuzztime list " +
	"memprofile mutexprofile parallel run short shuffle skip timeout trace v")

// goTestSwitches are those of them that take no value from the next word.
var goTestSwitches = strings.Fields("benchmem failfast fullpath short v")

// goArgs are the arguments of a Go program, or of a test with the flags of go test by the names
// that they have there: -run is unknown to the test binary, which prints all that it knows then.
func (t LaunchTarget) goArgs() []string {
	args := slices.Clone(t.Args)
	if t.Mode != "test" {
		return args
	}
	valued := false // whether the flag before, which kode does not know, may have taken this word
	for i := 0; i < len(args); i++ {
		name, _, given := strings.Cut(args[i], "=")
		flag := strings.TrimLeft(name, "-")
		switch dashes := len(name) - len(flag); {
		case flag == "args" && dashes > 0:
			return slices.Delete(args, i, i+1) // what follows is for the test itself
		case args[i] == "--", dashes == 0 && !valued:
			return args // the test takes nothing behind that for a flag
		case (dashes == 1 || dashes == 2) && slices.Contains(goTestFlags, flag):
			args[i] = "-test." + flag + strings.TrimPrefix(args[i], name)
			if !given && !slices.Contains(goTestSwitches, flag) {
				i++ // its value
			}
			valued = false
		default:
			valued = dashes > 0 && !given
		}
	}
	return args
}

func dotRelativeTarget(slashRel string) string {
	cleaned := filepath.ToSlash(filepath.Clean(slashRel))
	if cleaned == "." {
		return "."
	}
	if strings.HasPrefix(cleaned, "./") {
		return cleaned
	}
	return "./" + cleaned
}

func debugpyAdapterSpec() AdapterSpec {
	return AdapterSpec{
		Language:    "python",
		Name:        "debugpy",
		Binary:      "debugpy-adapter",
		Extensions:  []string{".py"},
		Transport:   TransportStdio,
		AdapterID:   "debugpy",
		EvalContext: "watch", // repl also runs statements
		Commands: func(mode, slashRel string) [][]string {
			if mode == "test" {
				return [][]string{{"pytest", slashRel}, {"python3", "-m", "pytest", slashRel}}
			}
			return [][]string{{"python3", slashRel}}
		},
		BuildLaunchArgs: func(target LaunchTarget) (map[string]any, error) {
			launch := map[string]any{
				"cwd":            target.Worktree,
				"console":        "internalConsole",
				"redirectOutput": true,
				// A subprocess would want a session of its own.
				"subProcess": false,
				// These groups are names of methods and dunder attributes.
				"variablePresentation": map[string]any{"special": "hide", "function": "hide"},
				"python":               []string{projectPython(target.Worktree)},
				"args":                 append([]string{}, target.Args...),
			}
			if target.Mode == "test" {
				launch["module"] = "pytest"
				launch["args"] = append([]string{target.TargetPath}, target.Args...)
			} else {
				launch["program"] = target.absPath()
			}
			return launch, nil
		},
	}
}

// projectPython is the interpreter of the project's virtual environment, or the
// one on PATH: the adapter's own has none of the project's packages.
func projectPython(worktree string) string {
	for _, dir := range []string{".venv", "venv"} {
		python := filepath.Join(worktree, dir, "bin", "python")
		if info, err := os.Stat(python); err == nil && info.Mode().IsRegular() {
			return python
		}
	}
	return "python3"
}

func jsDebugAdapterSpec() AdapterSpec {
	return AdapterSpec{
		Language:     "javascript",
		Name:         "js-debug",
		Binary:       "js-debug-adapter",
		Extensions:   []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts"},
		Transport:    TransportUnixServer,
		AddrArg:      func(sockPath string) string { return sockPath },
		AdapterID:    "pwa-node",
		EvalContext:  "watch",
		ChildSession: true,
		PlacesLate:   true,
		Commands:     func(_, slashRel string) [][]string { return [][]string{{"node", slashRel}} },
		BuildLaunchArgs: func(target LaunchTarget) (map[string]any, error) {
			// A file of node:test tests runs them by itself, so a test starts
			// like a program.
			return map[string]any{
				"type":          "pwa-node",
				"name":          target.TargetPath,
				"program":       target.absPath(),
				"cwd":           target.Worktree,
				"args":          append([]string{}, target.Args...),
				"console":       "internalConsole",
				"outputCapture": "std",
				"skipFiles":     []string{"<node_internals>/**"},
				// ponytail: one session, so worker and child processes run free.
				"autoAttachChildProcesses": false,
			}, nil
		},
	}
}

// lldbDAPName is the name of the lldb-dap adapter: its name in DAP, its
// adapter id, and the binary that runs it.
const lldbDAPName = "lldb-dap"

func lldbAdapterSpec() AdapterSpec {
	return AdapterSpec{
		Language:   "native",
		Name:       lldbDAPName,
		Binary:     lldbDAPName,
		Extensions: []string{".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".rs", ".swift", ".zig"},
		Transport:  TransportStdio,
		AdapterID:  lldbDAPName,
		// In repl context the text may be an LLDB command, "platform shell" for one.
		EvalContext: "watch",
		PlacesLate:  true, // of a shared library
		Commands:    func(_, slashRel string) [][]string { return [][]string{{dotRelativeTarget(slashRel)}} },
		BuildLaunchArgs: func(target LaunchTarget) (map[string]any, error) {
			if !isNativeExecutable(os.Open(target.absPath())) {
				return nil, fmt.Errorf("%s is not an executable: compile it with debug information and pass the binary as program", target.TargetPath)
			}
			return map[string]any{
				"program": target.absPath(),
				"cwd":     target.Worktree,
				"args":    append([]string{}, target.Args...),
			}, nil
		},
		AttachArgs: func(pid int) map[string]any {
			return map[string]any{"pid": pid, "stopOnEntry": true}
		},
	}
}

// isNativeExecutable takes the result of opening a file and tells whether it is
// an executable in ELF or Mach-O format.
func isNativeExecutable(f *os.File, err error) bool {
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return false
	}
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return false
	}
	return slices.Contains([]string{"\x7fELF", "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe"}, string(magic))
}

// adapterDirs are where toolchains and editors keep adapters off PATH.
func adapterDirs(home string) []string {
	dirs := []string{
		"/Library/Developer/CommandLineTools/usr/bin",
		"/Applications/Xcode.app/Contents/Developer/usr/bin",
		"/opt/homebrew/opt/llvm/bin",
		"/usr/local/opt/llvm/bin",
	}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "nvim", "mason", "bin"))
	}
	return dirs
}

// adaptersFor returns the specs that can debug the target, in order of preference.
func (m *Manager) adaptersFor(relOS, slashRel string) ([]AdapterSpec, error) {
	info, err := m.wsRoot.Stat(relOS)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return m.adaptersForExt(m.sourceExtension(relOS)), nil
	}
	if specs := m.adaptersForExt(filepath.Ext(slashRel)); len(specs) > 0 {
		return specs, nil
	}
	if isNativeExecutable(m.wsRoot.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)) {
		if i := slices.IndexFunc(m.adapters, func(s AdapterSpec) bool { return s.Language == "native" }); i >= 0 {
			return m.adapters[i : i+1], nil
		}
	}
	return nil, fmt.Errorf("no debug adapter for %s", slashRel)
}

func (m *Manager) adaptersForExt(ext string) []AdapterSpec {
	var specs []AdapterSpec
	for _, spec := range m.adapters {
		if slices.Contains(spec.Extensions, strings.ToLower(ext)) {
			specs = append(specs, spec)
		}
	}
	return specs
}

// sourceExtension is the extension of the sources in a directory; without any it
// is taken for a Go package, whose files may all be further down.
func (m *Manager) sourceExtension(relOS string) string {
	entries, _ := fs.ReadDir(m.wsRoot.FS(), filepath.ToSlash(relOS))
	for _, spec := range m.adapters {
		for _, ext := range spec.Extensions {
			if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return filepath.Ext(e.Name()) == ext }) {
				return ext
			}
		}
	}
	return ".go"
}

// knownAdapters lists the adapters by name with the binary each would use.
func (m *Manager) knownAdapters() []AdapterInfo {
	var known []AdapterInfo
	for _, spec := range m.adapters {
		i := slices.IndexFunc(known, func(a AdapterInfo) bool { return a.Name == spec.Name })
		if i < 0 {
			i = len(known)
			known = append(known, AdapterInfo{Name: spec.Name})
		}
		if known[i].Path == "" {
			if resolved, err := m.findSafeBinary(spec, false); err == nil {
				known[i].Path = resolved.BinaryPath
			}
		}
	}
	return known
}

// installedAdapter returns the first of specs whose binary is there and safe.
func (m *Manager) installedAdapter(specs []AdapterSpec) (ResolvedAdapter, error) {
	var missing []string
	for _, spec := range specs {
		resolved, err := m.findSafeBinary(spec, true)
		if err == nil {
			return resolved, nil
		}
		missing = append(missing, err.Error())
	}
	return ResolvedAdapter{}, errors.New(strings.Join(missing, "; "))
}
