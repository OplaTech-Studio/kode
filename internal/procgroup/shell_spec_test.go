package procgroup_test

import (
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// The shell must run the command string exactly as written: no startup files,
// no environment functions and no glob failure.
func TestShellSpecDisablesStartupFilesAndFailsNoGlob(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		shell     procgroup.Shell
		wantArgs  []string
		wantFirst string
	}{
		{
			name:      "zsh",
			shell:     procgroup.Shell{Name: "zsh", Path: "/bin/zsh"},
			wantArgs:  []string{"-f", "-o", "NO_EQUALS", "-o", "NO_NOMATCH", "-c", "echo *.go"},
			wantFirst: "zsh",
		},
		{
			name:      "bash",
			shell:     procgroup.Shell{Name: "bash", Path: "/bin/bash"},
			wantArgs:  []string{"--noprofile", "--norc", "-p", "-c", "echo *.go"},
			wantFirst: "bash",
		},
		{
			name:      "sh",
			shell:     procgroup.Shell{Name: "sh", Path: "/bin/sh"},
			wantArgs:  []string{"-c", "echo *.go"},
			wantFirst: "sh",
		},
		{
			name:      "other",
			shell:     procgroup.Shell{Name: "fish"},
			wantArgs:  []string{"-c", "echo *.go"},
			wantFirst: "fish",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := []string{"PATH=/bin"}
			spec := tc.shell.Spec("echo *.go", "/work", env)
			if spec.Path != tc.wantFirst {
				t.Errorf("Path = %q, want %q", spec.Path, tc.wantFirst)
			}
			if !slices.Equal(spec.Args, tc.wantArgs) {
				t.Errorf("Args = %q, want %q", spec.Args, tc.wantArgs)
			}
			if spec.Dir != "/work" || !slices.Equal(spec.Env, env) {
				t.Errorf("Dir/Env = %q/%q, want the ones given", spec.Dir, spec.Env)
			}
		})
	}
}

func TestDefaultsNameAShellAndOnlyKnownMissingPrograms(t *testing.T) {
	t.Parallel()

	shell := procgroup.DefaultShell()
	if !slices.Contains([]string{"zsh", "bash", "sh"}, shell.Name) {
		t.Errorf("default shell = %+v, want zsh, bash or sh", shell)
	}
	if shell.Path == "" {
		t.Errorf("default shell has no path: %+v", shell)
	}
	habits := []string{"git", "python3", "node", "rg", "jq", "curl", "make"}
	for _, name := range procgroup.Missing() {
		if !slices.Contains(habits, name) {
			t.Errorf("Missing reported unknown program %q", name)
		}
	}
}
