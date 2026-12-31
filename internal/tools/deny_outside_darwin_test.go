package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// On a Mac one file has many names: in any case of its letters, below /tmp and /var with and
// without /private, and below the volume that all of it lies on. A rule closes it under each.
func TestDenyPathsHoldForEveryNameThatAMacGivesAFile(t *testing.T) {
	inTmp, err := os.MkdirTemp("/tmp", "kode-deny-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(inTmp) })
	if err := os.WriteFile(filepath.Join(inTmp, "key.txt"), []byte(deniedText+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := setupTestSuiteEnv(t, "default")
	home := deniedHome(t, env) // with its links followed
	t.Setenv("HOME", home)
	short, ok := strings.CutPrefix(home, "/private")
	if !ok {
		short = home
	}
	const volume = "/System/Volumes/Data"
	names := map[string][]string{
		"home": {
			"~/PRIVATE/Key.TXT", home + "/Private/KEY.txt", short + "/private/key.txt", strings.ToUpper(short) + "/private/key.txt",
			volume + home + "/private/key.txt", volume + home + "/PRIVATE/key.txt", home + "/ALIAS/key.txt", short + "/docs/NOTES.txt",
		},
		"tmp": {inTmp + "/key.txt", "/private" + inTmp + "/key.txt", "/PRIVATE" + inTmp + "/KEY.txt", volume + "/private" + inTmp + "/key.txt"},
	}
	for _, c := range []struct{ files, rule string }{
		{"home", "~/private/**"}, {"home", "~/Private"}, {"home", short + "/private/**"}, {"home", home + "/private"}, {"home", strings.ToUpper(home) + "/private/**"},
		{"tmp", inTmp + "/**"}, {"tmp", "/private" + inTmp}, {"tmp", "/TMP/" + filepath.Base(inTmp) + "/*.txt"},
	} {
		for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAuto, agent.ModeBypass} {
			opensNone(t, env, mode, c.rule, home, names[c.files])
		}
	}
}

// opensNone reads each of names with the two tools that open files, under one rule.
func opensNone(t *testing.T, env *testSuiteEnv, mode agent.Mode, rule, home string, names []string) {
	t.Helper()
	asked := 0
	reg := denyingRegistry(t, env, mode, &asked, rule)
	for _, p := range names {
		if _, err := os.Stat(strings.Replace(p, "~", home, 1)); err != nil {
			t.Logf("not a name of the file here: %v", err)
		}
		for tool, args := range map[string]map[string]any{"read_file": {"path": p}, "bash": {"command": "cat " + p}} {
			out, err := reg.Execute(t.Context(), tool, mustJSON(t, args))
			if err != nil {
				t.Fatal(err)
			}
			if !out.IsError || strings.Contains(out.Content, deniedText) {
				t.Errorf("%s, rule %s: %s %s: %q", mode, rule, tool, p, out.Content)
			}
		}
	}
	if asked > 0 {
		t.Errorf("%s, rule %s: %d questions about files that nobody may read", mode, rule, asked)
	}
}
