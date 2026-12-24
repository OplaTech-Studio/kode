//go:build integration

package codeindex_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The expectations of the gitignore table are what the installed git does.
func TestGitignoreTableAgreesWithGit(t *testing.T) {
	t.Parallel()
	for _, tc := range gitignoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			work := filepath.Join(t.TempDir(), "repo")
			writeGitignoreCase(t, work, tc)
			var out []byte
			for _, args := range [][]string{{"init", "-q"}, {"ls-files", "-z", "--others", "--exclude-standard"}} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = work
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
				var err error
				if out, err = cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			got := slices.Sorted(slices.Values(strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })))
			if want := slices.Sorted(slices.Values(tc.kept)); !slices.Equal(got, want) {
				t.Errorf(".gitignore %q: git tracks %q, table says %q", tc.ignore, got, want)
			}
		})
	}
}
