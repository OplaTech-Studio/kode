package procgroup

import (
	"os/exec"
	"sync"
)

// Shell is the program that runs command strings.
type Shell struct {
	Name string
	// Path is where Name was found, "" when no shell was.
	Path string
}

// DefaultShell is the shell of this process, looked up once: what the model is
// told and what runs its commands must not drift apart.
var DefaultShell = sync.OnceValue(func() Shell { return FindShell(exec.LookPath) })

// FindShell picks zsh, or on a machine without it bash, or sh. With none of
// them it still names zsh, so running a command fails with a clear error.
func FindShell(lookPath func(string) (string, error)) Shell {
	for _, name := range []string{"zsh", "bash", "sh"} {
		if path, err := lookPath(name); err == nil {
			return Shell{Name: name, Path: path}
		}
	}
	return Shell{Name: "zsh"}
}

// habits are programs that models reach for without looking whether they are there.
var habits = []string{"git", "python3", "node", "rg", "jq", "curl", "make"}

// Missing is which of those are not on this machine, looked up once.
var Missing = sync.OnceValue(func() []string { return missing(exec.LookPath) })

func missing(lookPath func(string) (string, error)) (names []string) {
	for _, name := range habits {
		if _, err := lookPath(name); err != nil {
			names = append(names, name)
		}
	}
	return names
}

// Spec runs cmd the way a policy read it: the shell sources no startup files,
// takes no functions from the environment (bash -p, which also ignores
// BASH_ENV) and does not turn "=cmd" into a program path (zsh). A pattern that
// matches no file stays as it is in all of them: models write
// "grep --include=*.go" as for bash, and zsh would refuse to run it.
func (s Shell) Spec(cmd, dir string, env []string) Spec {
	args := []string{"-c", cmd}
	switch s.Name {
	case "zsh":
		args = []string{"-f", "-o", "NO_EQUALS", "-o", "NO_NOMATCH", "-c", cmd}
	case "bash":
		args = []string{"--noprofile", "--norc", "-p", "-c", cmd}
	}
	return Spec{Path: s.Name, Args: args, Dir: dir, Env: env}
}
