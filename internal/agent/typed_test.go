package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// typedAs says how what is typed is decided about: sure is false where a person may say yes
// for all that comes.
type typedAs struct {
	typed Typed
	want  Decision
	sure  bool
}

func checkTyped(t *testing.T, mode string, perms config.PermissionsConfig, cases map[string]typedAs) {
	t.Helper()
	perms.DefaultMode = mode
	auth, err := NewAuthorizer(AuthorizerOptions{Config: perms, WorktreeRoot: t.TempDir(), HomeKodeDir: t.TempDir(), SandboxAvailable: mode == "auto"})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range cases {
		if got := auth.EvaluateTyped(c.typed); got.Decision != c.want || got.Unsure == c.sure {
			t.Errorf("%s in %s: %s, unsure %v (%s), want %s, unsure %v", name, mode, got.Decision, got.Unsure, got.Reason, c.want, !c.sure)
		}
	}
}

// A rule holds for what is typed, or is asked about where nobody can tell. Each line here
// ran a forbidden command, or read a forbidden file, in a real shell.
func TestARuleHoldsForWhatIsTyped(t *testing.T) {
	t.Parallel()
	perms := config.PermissionsConfig{DenyCommands: []string{"touch", "git push", "rm -rf"}, DenyPaths: []string{"src/key.txt", "*.pem"}}
	cases := map[string]typedAs{
		"plain":                    {Typed{New: "touch a\n"}, DecisionDeny, true},
		"before enter":             {Typed{Before: "tou", New: "ch a\n"}, DecisionDeny, true},
		"after an even backslash":  {Typed{New: "echo x\\\\\ntouch a\n"}, DecisionDeny, true},
		"over two lines":           {Typed{Before: "tou\\\n", New: "ch a\n"}, DecisionDeny, true},
		"after a comment":          {Typed{Before: "echo x #\\\n", New: "touch a\n"}, DecisionDeny, true},
		"after another program":    {Typed{Before: ")\nrm -f", New: "r victim\n"}, DecisionDeny, true},
		"over lines after one":     {Typed{Before: ")\ntou\\\n", New: "ch a\n"}, DecisionDeny, true},
		"not ended":                {Typed{New: "touch a &&\n"}, DecisionAsk, true},
		"in a block that is open":  {Typed{New: "{ touch a\n"}, DecisionAsk, true},
		"in capitals":              {Typed{New: "if (1) git push\n"}, DecisionAsk, true},
		"hidden in an open block":  {Typed{New: "{ t\\ou'c'h a\n"}, DecisionAsk, true},
		"with a quote open":        {Typed{New: "touch a 'b\n"}, DecisionAsk, true},
		"two words, block open":    {Typed{New: "{ git -C x push\n"}, DecisionAsk, true},
		"other flags, zsh":         {Typed{New: "if [[ -n x ]] rm -fr victim\n"}, DecisionAsk, false},
		"as numbers, zsh":          {Typed{New: "if [[ -n x ]] $'\\164ouch' a\n"}, DecisionAsk, false},
		"no shell":                 {Typed{New: "print('a', 1 != 2)\n"}, DecisionAsk, false},
		"from the history":         {Typed{New: "!!:1*\n"}, DecisionAsk, false},
		"changed from the history": {Typed{New: "^echo ^\n"}, DecisionAsk, false},
		"from it by a command":     {Typed{New: "fc -s tou\n"}, DecisionAsk, false},
		"after keys that move":     {Typed{New: "\n", Unsure: true}, DecisionAsk, false},
		"a file":                   {Typed{New: "cat src/key.txt\n"}, DecisionDeny, true},
		"a file from its folder":   {Typed{Before: "cd src\n", New: "cat key.txt\n"}, DecisionAsk, true},
		"a file for an editor":     {Typed{New: ":e src/key.txt\n"}, DecisionAsk, true},
		"a kind of file":           {Typed{New: "open('a.pem')\n"}, DecisionAsk, true},
		"a file that came later":   {Typed{New: "grep -r x .\n", Hidden: false, Open: "src/key.txt"}, DecisionAsk, false},
		"nothing of it":            {Typed{New: "ls -la\n"}, DecisionAllow, true},
		"what had its answer":      {Typed{Before: "touch a\n", New: "ls\n"}, DecisionAllow, true},
		"enter after it":           {Typed{Before: "touch a", New: "\n"}, DecisionAllow, true},
	}
	checkTyped(t, "bypassPermissions", perms, cases)
	delete(cases, "a file for an editor") // a command that auto mode asks about in its own way
	checkTyped(t, "auto", perms, cases)
	checkTyped(t, "auto", perms, map[string]typedAs{
		"a pattern for a name": {Typed{New: "/usr/bin/t?uch a\n", Hidden: true}, DecisionAsk, false},
		"braces for a name":    {Typed{New: "tou{ch,} a\n", Hidden: true}, DecisionAsk, false},
		"a name from a shell":  {Typed{New: "$(echo tou)ch a\n", Hidden: true}, DecisionAsk, false},
	})
}

func TestWithoutARuleNothingTypedIsAskedAbout(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"auto", "bypassPermissions"} {
		checkTyped(t, mode, config.PermissionsConfig{}, map[string]typedAs{
			"history":              {Typed{New: "!!\n", Unsure: true}, DecisionAllow, true},
			"no shell":             {Typed{New: "print('a')\n"}, DecisionAllow, true},
			"home":                 {Typed{New: "rm -rf ~\n"}, DecisionAsk, true},
			"home, no bash":        {Typed{New: "if [[ -n x ]] rm -rf ~/\n"}, DecisionAsk, true},
			"home, after no shell": {Typed{Before: ")\nrm -rf ", New: "~\n"}, DecisionAsk, true},
			"a folder, no bash":    {Typed{New: "if [[ -n x ]] rm -rf ~/a/b\n"}, DecisionAllow, true},
		})
	}
}

// A cd says where the paths of later lines begin, wherever it stands, and is itself decided
// about once.
func TestACdIsFollowedAndNotAskedAboutAgain(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, p := range []string{"src/key.txt", "private/a.txt"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := NewAuthorizer(AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "bypassPermissions", DenyPaths: []string{"src/key.txt", "private/**"}},
		WorktreeRoot: root, HomeKodeDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, before := range []string{"cd src && ls\n", ")\ncd src\n", "if true; then cd src; fi\n"} {
		if got := auth.EvaluateTyped(Typed{Before: before, New: "cat k*\n"}); got.Decision == DecisionAllow {
			t.Errorf("after %q the file is read", before)
		}
	}
	for _, line := range []string{"ls\n", "pwd\n", "date\n"} {
		if got := auth.EvaluateTyped(Typed{Before: "cd private\n", New: line}); got.Decision != DecisionAllow {
			t.Errorf("%q asks for the cd before it: %s", line, got.Reason)
		}
	}
}
