package tools

import "testing"

func TestWhichCommandsMakeARepositoryHere(t *testing.T) {
	t.Parallel()
	for command, branch := range map[string]string{
		"git init": "", "git init -q -b main": "main", "npm i; git init . && git add -A": "", "git init --initial-branch=dev/x 2>&1 | tail -1": "dev/x",
	} {
		if m := gitInit.FindStringSubmatch(command); m == nil || m[1] != branch {
			t.Errorf("%q: %q", command, m)
		}
	}
	for _, command := range []string{"git init sub", "git init --bare", "git init --template=x", "git init --separate-git-dir=x", "echo git init", "git init -b --template=x"} {
		if gitInit.MatchString(command) {
			t.Errorf("%q is taken for one", command)
		}
	}
}
