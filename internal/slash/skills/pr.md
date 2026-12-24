---
name: pr
description: prepare the branch, title and text of a pull request for you to send
argument-hint: "[base branch] [what to say]"
disable-model-invocation: true
---
Prepare a pull request from the current work, up to the one command that the user sends.

What the user typed after the command: $ARGUMENTS

1. Find the base branch: the one the user named, or what `git rev-parse --abbrev-ref origin/HEAD` prints. If you are on the base branch, make a new branch with `git switch -c`, named like the others of this repository.
2. If there are uncommitted changes that belong to this work, commit them: stage files by name, and write the message like the last ones in `git log`. Leave the others alone and tell the user about them.
3. Read all of it: `git log <base>..HEAD` and `git diff <base>...HEAD`. If the branch has no commit of its own, say so and stop.
4. Write the title and the text. Use the repository's pull request template if it has one. Say what changes for whoever uses the code, why, and how it was tested. Name only tests that really ran, and run them now if none did.
5. Your commands cannot read the user's GitHub or SSH sign-in, so do not run `git push` or `gh`. Write the text to a file in "$TMPDIR" with a quoted heredoc, and print its full path.
6. End your answer with the title, the text, and this line for the user to send, filled in. Neither the title nor a branch may have a single quote in it.

! git push -u origin '<branch>' && gh pr create --base '<base>' --title '<title>' --body-file '<path>'
