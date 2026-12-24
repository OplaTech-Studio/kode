//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A review of a pull request needs no permission to run commands: gh runs as
// a command of the user, with the user's environment, also in plan mode.
func TestIntegrationReviewOfAPullRequestInPlanMode(t *testing.T) {
	bin := t.TempDir()
	put(t, bin, "gh", "#!/bin/sh\necho \"$* as $GH_TOKEN in $(pwd)\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "user-sign-in")
	env := newPrintEnv(t, "", answerDone)
	repo, err := filepath.EvalSymlinks(env.repoDir)
	if err != nil {
		t.Fatal(err)
	}
	res := env.run(t, nil, "--permission-mode", "plan", "-p", "/review 47 the locks")
	if res.err != nil || len(res.requests) != 1 || !strings.Contains(res.stdout, "done") {
		t.Fatalf("run = %+v", res)
	}
	sent := string(res.requests[0]["messages"])
	for _, want := range []string{"Review a change to this repository", "command: 47 the locks", "pr view 47 as user-sign-in in " + repo, "pr diff 47 as user-sign-in"} {
		if !strings.Contains(sent, want) {
			t.Errorf("the request lacks %q", want)
		}
	}

	put(t, bin, "gh", "#!/bin/sh\necho 'no such pull request' >&2\nexit 1\n", 0o755)
	if res = env.run(t, nil, "-p", "/review 48"); res.err == nil || !strings.Contains(res.err.Error(), "no such pull request") || len(res.requests) != 0 {
		t.Errorf("a pull request that is not there: %v after %d requests", res.err, len(res.requests))
	}
}
