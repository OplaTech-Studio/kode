---
name: commit
description: commit the current changes, with a message like those before it
argument-hint: "[what to say or leave out]"
disable-model-invocation: true
---
Commit the current changes of this repository.

What the user typed after the command: $ARGUMENTS

1. Run `git status`, `git diff HEAD` and `git log -10`. If there is nothing to commit, say so and stop.
2. Decide what belongs in the commit. If something is staged, commit exactly that. If not, stage files by name, never with `git add -A`, and leave out secrets, dotenv files, generated output and edits that have nothing to do with the rest. If the changes are independent of each other, make one commit for each.
3. Write the message like the ones in the log: the same language, format and tense. The subject says what changes for whoever uses the code. The body says why, when the diff does not show it.
4. Commit. Do not amend a commit, switch the branch or use `--no-verify` unless the user asked for it. If a hook refuses the commit, fix what it reports and commit again. If signing fails, that is because your commands cannot read the user's keys: give the user the finished command to send, on a line that starts with `! `.
5. Say which commits you made and what you left out. Do not push.
