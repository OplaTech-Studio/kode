//go:build integration

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shellOnlyPath is a PATH directory in base that holds nothing but shell.
func shellOnlyPath(t *testing.T, base, shell string) string {
	t.Helper()
	program, err := exec.LookPath(shell)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(program, filepath.Join(bin, shell)); err != nil {
		t.Fatal(err)
	}
	return bin
}

// bashCallServer is a model that runs command with the bash tool, then stops.
func bashCallServer(t *testing.T, command string) string {
	t.Helper()
	args, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(string(args))
	if err != nil {
		t.Fatal(err)
	}
	return newFakeSSEServer(t, func(turn, _ int) []string {
		delta := `{"content":"done"}`
		if turn == 1 {
			delta = `{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"bash","arguments":` + string(quoted) + `}}]}`
		}
		return []string{`data: {"choices":[{"delta":` + delta + `}]}`, `data: [DONE]`}
	}).URL
}

// Without zsh on PATH the model's commands run in bash, or in sh, without the
// user's startup files and shell functions.
func TestCommandsRunWithoutZsh(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for shell, extraEnv := range map[string][]string{
		"bash": {"BASH_FUNC_printf%%=() { echo hijacked; }", "BASH_FUNC_printf()=() { echo hijacked; }"},
		"sh":   nil, // may be bash under that name, which takes functions from the environment
	} {
		t.Run(shell, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			startup := filepath.Join(base, "startup")
			if err := os.WriteFile(startup, []byte("printf 'startup file ran '\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			homeDir, repoDir := newTUITestRepo(t, bashCallServer(t,
				"x='two words'; printf '<%s>' $x \"$0\" > out; read line <<END\nhere document\nEND\nprintf '%s' \"$line\""), "")

			// Landlock lets no command make a file in the worktree's own directory.
			if err := os.WriteFile(filepath.Join(repoDir, "out"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, self, "-p", "go", "--output-format", "stream-json", "--permission-mode", "auto", "--cwd", repoDir)
			cmd.Env = append(append(os.Environ(),
				execMainEnv+"=1", "GORACE=atexit_sleep_ms=0",
				"PATH="+shellOnlyPath(t, base, shell), "HOME="+base, "KODE_HOME="+homeDir, "KODE_API_KEY=test",
				"BASH_ENV="+startup, "ENV="+startup,
			), extraEnv...)
			stdout, err := cmd.Output()
			if err != nil {
				t.Fatalf("kode -p: %v\n%s", err, stdout)
			}
			if !strings.Contains(string(stdout), `"content":"here document"`) {
				t.Errorf("the command printed something else: %s", stdout)
			}
			written, _ := os.ReadFile(filepath.Join(repoDir, "out"))
			if got := string(written); got != "<two><words><"+shell+">" {
				t.Errorf("the command wrote %q", got)
			}
		})
	}
}
