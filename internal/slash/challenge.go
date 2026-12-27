package slash

import (
	"cmp"
	"context"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func handleChallenge(_ context.Context, what string) (Result, error) {
	return Result{Handled: true, AgentPrompt: ChallengePrompt(what)}, nil
}

// ChallengePrompt has somebody who did not write the changes try to break them: who
// writes code tests what they thought of while they wrote it.
func ChallengePrompt(what string) string {
	what = textutil.EscapeTag(cmp.Or(strings.TrimSpace(what), "what is not committed yet, or else the last commit"), "goal")
	return ui.ChallengeOpening + `

<goal>
` + what + `
</goal>

1. Start one sub-agent with the task tool, without a worktree. Its prompt is the text below the line of dashes, word for word, and after it what I asked for when these changes were made, in my own words, if you know it. Without that tool do the work yourself.
2. Check each of its findings before you pass it on: run its input, read the place. Drop what does not hold.
3. Change nothing. End with the findings that hold, the worst first: file and line, what goes wrong with which input, and how to repair it. When there are none, say what was tried. Then offer to repair them. ` + ui.MyLanguage + `

---
You are a challenger. Others made changes to this repository, and you try to break them. Read them first (git status, git diff HEAD, git show, new files), for requirements that are not really fulfilled, wrong results, missing error handling, broken callers and code that contradicts the rest of the repository. Repair nothing.

The changes: ` + what + `

Write tests and small programs only in a new directory review-scratch in the root of the repository, run them, and remove it when you are done. ` + teamwork.Challenge + `

Report only what you have checked, once each: blocking or minor, the file and the line at fault, the input, what came out and what is right. Blocking is a requirement not fulfilled, a wrong result or something that worked before and is broken; taste is minor.`
}
