<p align="center">
  <img src="assets/readme/mascot.svg" width="320" alt="kode's axolotl pixel mascot: a pink axolotl with teal gills and a purple headband.">
</p>

<h3 align="center">One coding agent in your terminal, or twenty of them on one job.</h3>

<p align="center">
  kode solved the same tasks with 39 to 60% fewer prompt tokens than four other agents on the same model,<br>
  its teams check their own work before you have to,<br>
  and with <a href="https://github.com/OplaTech-Studio/memory-zone">Memory Zone</a> what one session learns, every other one knows.
</p>

<p align="center">
  <a href="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml"><img src="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/OplaTech-Studio/kode" alt="Go version from go.mod"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/OplaTech-Studio/kode" alt="MIT license"></a>
</p>

<p align="center">
  <img src="assets/readme/swarm-kanban.png" width="880" alt="The kanban board of a /swarm in kode's terminal, with the goal 'Make checkout safe to retry'. Fourteen tasks stand in four framed columns: four are waiting, six in work, one is blocked with the question '24h or 7d?', three are done; each names its owner and what it waits for. The column with the highlighted task has a bright frame, the one with the blocked task a yellow one. A box below shows all eight members, each with an axolotl of its own colour, what it is doing and what it has used: two run tests, four are thinking, one is stuck and has yellow gills, and one sleeps because there is nothing to do. The next box has the latest activity, a line for each event: finished tasks, a blocked one, reports, questions, answers and a finding. Under it are the highlighted task in a few lines and the box for a message to the lead.">
</p>

<p align="center"><sub>A lead and eight members on one job, on the board that <code>/swarm board</code> opens. The boards, sessions and edits pictured on this page are recordings of the real kode with a scripted model: what the agents say is made up, and so are the tokens and prices.</sub></p>

## What sets kode apart

- **Teams that check themselves.** Sub-agents for side work, `/swarm` for a job that splits, `/teamwork` for a project that has to be right. Everyone in a team who changes files does it in a git worktree of their own, and your checkout stays as it is until the result is checked and applied.
- **A memory that outlives the session.** kode remembers decisions, conventions and traps by itself, and has them at hand when it opens the file they are about. [Memory Zone](#memory-zone-what-one-agent-learns-the-next-one-knows), our memory server that you host yourself, carries them to every machine, every clone and every other agent.
- **It is easy on tokens.** 245k prompt tokens per solved task, against 402k to 608k for four other agents on the same model.
- **It works while you sleep.** Auto mode runs commands inside an OS sandbox and has a second model decide what would otherwise wait for you.
- **You keep the last word.** By default every edit and every command you have not allowed waits for your yes, and a deny rule always wins.
- **One file to install.** No Node, no Python, no daemon, no account with us.

## Install

kode runs on macOS and Linux, on arm64 and amd64. Take the binary of a [release](https://github.com/OplaTech-Studio/kode/releases):

```sh
v=v0.1.0 os=darwin arch=arm64   # or os=linux, arch=amd64
curl -fsSL https://github.com/OplaTech-Studio/kode/releases/download/$v/kode_${v}_${os}_${arch}.tar.gz | tar xz kode
sudo mv kode /usr/local/bin/
```

Or build it yourself, with [Go](https://go.dev/dl/) and a C compiler:

```sh
go install github.com/OplaTech-Studio/kode/cmd/kode@latest
```

Then pick a provider, a model and a key once, and start:

```sh
kode init
cd your-project
kode
```

Without a C compiler, `CGO_ENABLED=0` builds kode too, with simpler code outlines.

## Memory Zone: what one agent learns, the next one knows

Coding agents forget everything when a session ends: the decision you made on Monday, the trap that cost you Tuesday. **[Memory Zone](https://github.com/OplaTech-Studio/memory-zone)** is our answer, and it is a project of its own: a server with a temporal knowledge graph and a code index, on your own machine or in your own cloud. It takes one application container and a Neo4j database, under the MIT license like kode.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/memory-zone-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/memory-zone-light.png">
    <img src="assets/readme/memory-zone-light.png" width="880" alt="Diagram of Memory Zone. On the left are your agents: kode on your laptop, whose own graph comes first so that it works offline; kode on another machine or in another clone, which syncs in the background; and Claude Code, Cursor and Codex, which connect over MCP while a Git hook brings the code. All of them send facts and code to Memory Zone in the middle and get facts with their dates back. Memory Zone is a temporal knowledge graph and a code index on a server of your own. On the right, its dashboard shows you the graph in 2D and 3D, every fact and where it came from, and you can correct what is wrong. A fact that is contradicted is expired with a date, never overwritten.">
  </picture>
</p>

- **It keeps the history of a fact.** One that is contradicted is expired with a date, never silently overwritten, so an agent sees what is true now, what was true before, and since when.
- **It never stands in your way.** kode writes to a graph on your machine first and syncs in the background. When the server is down, you work on, and what is waiting goes out later.
- **Nobody has to ask for it.** The first message of a session searches the memory by itself, and so does each later one that begins a new subject. What matters is in the conversation before the work begins.
- **It works in every folder, and follows git projects across machines.** In a git repository, move it, clone it again or open it on another machine: the facts are there. In an ordinary folder (notes, documents, notebooks, the desktop or the home folder), the memory graph still syncs to Memory Zone under the folder's name, and when it later gets a commit or a git remote, kode offers to take its facts along.
- **Start on one machine, go on at the next.** Conversations go along with their task lists and plans. Open kode on your laptop and it says what you left on the desktop a few minutes ago; `/resume` goes on with it, and `/artifacts` shows the plans of both. The files themselves come through git, so kode tells you when some were not committed there. The server needs no LLM for any of it. A later conversation about the same thing is told what the summary of a long one said, on every machine.
- **It knows you, not only the project.** Tell kode once that you want short answers or commits in English in all projects, and every session of every project starts with that, on all your machines. Take it back anywhere, and it is gone everywhere. The lines are in `~/.kode/MEMORY.md`, for you to read and edit.
- **It learns how to work here.** After long work in auto mode in which commands failed, kode notes in the memory of the project what the next session should know from the start: that a program is missing here, how long the tests take, which of them fail anyway. It shows each line it notes, `/memory` changes them, and `memory.learn: false` in `~/.kode/config.yaml` turns this off.
- **It knows your code too.** kode syncs its code index to the server and then finds a function by what it does, not by what it is called. In a folder without git, the code index stays on your machine while the memory graph syncs as usual.
- **It is not only for kode.** Claude Code, Cursor, Codex and any other client reach the same memory over MCP.

<p align="center">
  <a href="https://github.com/OplaTech-Studio/memory-zone"><img src="assets/readme/memory-zone.png" width="880" alt="The dashboard of Memory Zone with the graph of a demo project. The entity Adyen is selected: Stripe, a payments file, a feature flag and a metric are connected to it, and the panel beside the graph shows its summary and its relations, each with a link to where it came from. Below are the counts: 62 entities, 59 relations and 29 episodes."></a>
</p>

<p align="center"><sub>The dashboard of Memory Zone, here with its demo project: every entity the agents know, and for each fact the conversation it came from.</sub></p>

Start the server with Docker Compose as [its README](https://github.com/OplaTech-Studio/memory-zone#quickstart) shows, then type `/memory connect` in kode, once: every repository or folder you open after that has its memory there. Code and conversations wait for your yes, for one repository or for all of them (auto mode does not ask), and `/memory` turns the sharing of conversations off again. Secret files are never sent, and credentials are taken out of what is. Without a server, all of it stays in the graph on your machine. Either way you can look at it in the terminal with `/memory graph`:

<p align="center">
  <img src="assets/readme/memory-graph.png" width="880" alt="kode's /memory graph in the terminal: a 3D braille graph of a project's memory, with local facts, facts synced from Memory Zone and entities known to both marked differently, plus the legend, the node count and the selected entity's facts.">
</p>

## One session, many agents

### Sub-agents: the side work stays out of your conversation

A long search fills a conversation with files that you pay for again in every later request. kode hands it to an explorer on your fast model and gets back a summary. A `task` goes further: it edits and tests, in your checkout or in a worktree of its own, and takes follow-up questions afterwards, because it still has its conversation. When you change your mind while one works in the background, kode passes it on: the task reads it at its next step and goes on from where it is. You can open any of them while it works, write to it, or stop it.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/subagents-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/subagents-light.png">
    <img src="assets/readme/subagents-light.png" width="880" alt="Diagram of sub-agents. Your session sends a question to an explorer, which has read-only tools and the fast model, and gets a summary back. It sends a job to a task, which edits your checkout or works in a git worktree of its own, and gets a result back. What is in the worktree reaches your checkout when you apply it.">
  </picture>
</p>

### /swarm: a team that talks to each other

Give it a goal, or ask for a swarm in your own words: the model starts one itself, as it does with `/teamwork`, `/goal`, `/loop` and `/challenge`. Outside of auto mode it asks you first. It is not only for code: in an ordinary folder kode makes the git repository that a team needs by itself, so it can also write you a handbook or go through a pile of texts. Your session becomes the lead: it splits the work, puts the parts on a shared board and starts the members. Each has a role, a conversation and, if you like, a model of its own. They take tasks as these become ready, ask each other, send each other findings, and hand in evidence. What one of them hands in reaches the others while they still work. The lead can run your tests on everything together before it reports. In auto mode it then puts the result into your checkout, not committed; otherwise kode offers you the command for it.

**The board at the top of this page is the overview, and the rest is one click or key away.** Its columns are Waiting, Working, Blocked and Done. The one you are in has a bright frame, and Blocked turns yellow as soon as a task is stuck. Click a task to choose it and once more to open its agent; a click on a member opens it at once. On the keyboard, `tab` and the arrow keys move, `enter` opens the agent and `space` shows a task in full. What you type goes to the lead. The board opens as a plain list at first: `ctrl+s` switches between that and the columns, and kode remembers which one you like. The columns need a terminal at least 100 characters wide.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/swarm-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/swarm-light.png">
    <img src="assets/readme/swarm-light.png" width="880" alt="Diagram of /swarm. You give the lead a goal and get a report. The lead puts tasks on the board and exchanges messages with the members. Members take ready tasks from the board and return evidence. A reader only reads your checkout; each writer has a worktree and paths of its own. Members send each other messages. Their files go into a combined result, on which the lead runs your tests.">
  </picture>
</p>

**We pointed it at kode itself.** One run had 20 members at work at once on a low-cost DeepSeek model. They sent 352.7M input tokens, 98% of which came from the provider's prompt cache, and handed in about 35 reports, which led to 19 real defects fixed. When the machine slept for almost three hours in the middle of the work, the two sessions that were running went on by themselves.

### /teamwork: for a project that has to be right

Here kode itself, and not a model, decides what comes next and whether a milestone has passed. You approve a specification in which every requirement has a command or a check that proves it. kode then goes from milestone to milestone, runs the commands itself, and sends in a critic, a challenger and an auditor that took no part in the work. What they find goes back to the workers. What is still wrong after the repairs comes to you.

<p align="center">
  <img src="assets/readme/teamwork-board.png" width="880" alt="The board of a /teamwork run in kode's terminal, with the goal 'Add gift cards to the shop', in three boxes. Milestones: the first of three has passed its work, checks, critic, challenger and auditor; the second is in its first repair, because the critic found three faults, and its three repair tasks are in work; the third is still to come. Team: the three workers with their axolotls, two running a command and one thinking, and a count of 16 agents that have ended. Activity, a few words for each event: a worker finished four files, kode's check of requirement R2, that a card and money can pay one order, and its go vet passed, the critic stopped the milestone with three blocking findings and a minor one, the challenger and the auditor found nothing, and the milestone goes back for repair.">
</p>

<p align="center"><sub><code>/teamwork board</code>, the run at a glance: kode's own checks passed, the critic still found three faults, and three workers are repairing them. A click or a key shows the rest.</sub></p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/teamwork-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/teamwork-light.png">
    <img src="assets/readme/teamwork-light.png" width="880" alt="Diagram of /teamwork. You approve a specification with requirements, forbidden paths and a budget. An orchestrator plans milestones and gives workers their tasks. For every milestone, workers hand in their work from git worktrees, kode runs the checks in the OS sandbox, and a critic, a challenger and an auditor review it. Faults go back to the workers, for five rounds by default, then kode asks you. A final audit judges every requirement again, and you get a report and a worktree with the result.">
  </picture>
</p>

A run stops at the budget you gave it in dollars, tokens and minutes. It is saved at every step, so after a crash it goes on where it was. In auto mode it does not stand still when the repairs of a milestone are used up and only the challenger still finds something: it goes on, and the report names what is left open. Paths that you forbid are hidden from every agent, in the history of the repository too.

**Which one?** A sub-agent when the answer is all you need. `/swarm` when parts can be done side by side. `/teamwork` when independent checks are worth several times the tokens. For a small change, a plain session is the quickest and the cheapest. We had one small web app of about 2,000 lines written both ways with DeepSeek V4.1 Flash: a plain session took 12 minutes and $0.06, a team of three 31 minutes and $0.18.

### Agent View: every session on one screen

Start work, close the terminal, come back later. `kode agents` lists the sessions that go on in the background, with those that need you on top, and `/bg` sends the one you are in there, even in the middle of a turn. `/resume` brings it back. After a restart of the computer they go on with what they were at once you open them, or by themselves where `kode web` runs.

<p align="center">
  <img src="assets/readme/agent-view.png" width="880" alt="Agent View in the terminal, with nine sessions of one project. Two need input: one asks where the refund of an expired gift card goes, one asks for permission to run a command. Three are working: one edits a guide, one writes a file, one runs go test. Four are completed, each with its result in one line. Every line ends with the directory, the model, the cost and the age. Under the list, the panel of the first session shows its question with three answers to choose from, its branch and worktree, and what it has used.">
</p>

<p align="center"><sub><code>space</code> shows what a session asks, and takes your answer to a question without opening it. What needs your permission is asked in the session itself: <code>enter</code> opens it.</sub></p>

In a git repository, a session that you start there, with `kode --bg`, in the list or on your phone, gets a copy of its own, which is a git worktree, so it never overwrites your files. When its turn is over, `/worktrees`, there or in the repository, shows what it changed and applies it to your checkout; the session stays, and what it changes later is applied the same way. When you are done with it, `/worktrees remove` ends the session and removes its copy, once you have said yes; the conversation stays. What you have changed in your files meanwhile stays: both come together as in a merge of git, and where the same lines are concerned, kode leaves the file as it is and says how you get the rest. What you take out again stays out until you say otherwise: kode asks. A session that you send there with `/bg` stays in the folder it is in, and two of those share its files, as two terminals would.

For two conversations side by side, type `/bg` and run `kode` again, or start the second one with `kode --bg "fix the login test"`; `kode agents` lists them all. Each is a process of its own: one that crashes takes no other with it, and opening it starts it again from its transcript.

### kode web: the same sessions on your phone

Leave the computer, take the work with you. `kode web` shows a code in the terminal; scan it with your phone, and you read what kode writes while it writes it, formulas, charts and diffs included. Answer what it asks, tell it something while it works, stop it, or start the next session.

<p align="center">
  <img src="assets/readme/web.png" width="880" alt="kode web on three phones. The first lists the sessions: two need you, one asks to edit index.html and one to run git push origin main; one is working, and two are done. The second shows an answer about gradient descent with its formula and a chart of the loss after each step. The third asks before an edit: the change to index.html with removed lines in red and added lines in green, and the answers No, Yes, and Yes, allow all edits this session.">
</p>

In the middle of work, type `/remote-control` (or `/rc`) and scan the code: the phone is in this very conversation, with all that was said before. kode finishes the step it is at first. A `/goal` and a team go along and work on. The terminal goes on as it was. Both show the same and both can write, and the first answer to a question counts. Close the terminal window or `/quit` if you like: the session goes on, and `kode attach` opens it again. `/rc` shows a code for another device, `/rc off` closes the page again, unless another session or `kode web` keeps it open, which kode tells you, and `/stop` ends it. From there you can also begin something new, except a team, which you start in a terminal, and sign a device out. Without a session, `kode web` opens the same page.

It opens where you say: over Tailscale, for your own devices alone; in your home network; or at an address of your own with HTTPS in front. A code lets one device in, once, and you can sign each of them out. A yes from the phone counts only for exactly what the phone showed. Put it on the Home Screen, and it tells you when a session needs you or long work is done. Such a notification has the short name of the session and what kind of thing it wants, never a command, a file or an answer; to keep the name off a locked screen too, turn previews off in the settings of the phone. A session that is open in a terminal can be read there; `/remote-control` or `/bg` hands it over.

## Fewer tokens for the same work

The same model for every agent, six real tasks on two open source repositories, graded by hidden tests and checklists:

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/tokens-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/tokens-light.png">
    <img src="assets/readme/tokens-light.png" width="880" alt="Bar chart of the prompt tokens per solved task, lower is better, with the cost per solved task and the runs passed. kode: 245k tokens, $0.014, 7 of 7 passed. Codex CLI: 402k, $0.021, 7 of 7. Qwen Code: 460k, $0.035, 7 of 7. Claude Code via CCS: 589k, $0.045, 7 of 7. OpenCode: 608k, $0.022, 5 of 7. Measured with DeepSeek V4 Flash on 2026-12-17: six tasks, one run each and two for one of them.">
  </picture>
</p>

The first request is 2.8k tokens, against 7.5k to 15.6k for the others. The beginning of every request stays the same for the whole session, so the provider's cache keeps hitting, and old tool output is pruned in batches, because every prune costs a cache miss. MCP servers with many tools do not cost you either: once their schemas are large, kode keeps them out of the requests and looks a tool up when it is needed.

<sub>Measured on 2026-12-17 with DeepSeek V4 Flash; a recording proxy read the token counts from the provider's own answers. The most important caveat: it was one run per task (two for one of them) and the tasks were short, so take it as an early signal. Long sessions are not measured yet, kode did not win every single task, and recall across sessions was its weak spot; that has been worked on since, but not measured again. Claude Code ran on DeepSeek through CCS (Claude Code Switch), not on Claude models.</sub>

## Leave it alone overnight

Auto mode is made for hours without you. Commands run in the sandbox of the operating system, Seatbelt on macOS and Landlock on Linux: they write only inside your project and its temporary directory, have no network unless it is approved, and cannot read your credential stores. When something would need your approval, your fast model reads the action, the reason and what you typed, and allows or refuses it at once. The agent hears why, and looks for another way. A command that needs your keys, such as `kubectl` or `git push`, can run outside the sandbox, but only after you have read it and said yes; no model can say it for you. The same holds for `git commit`: nothing in the sandbox writes to `.git`, so the work of a night waits for you uncommitted. If you want no sandbox at all, `/config` turns it off. In auto mode the builds, tests, checks and formatters of your project, such as `go test`, `npm run lint` or `make test`, then run at once, and the second model judges every other command that no rule of yours allows; `permissions.deny_paths` then keeps out only what a command names. A git command that would print a file named there, out of an old commit or the index, asks first in every mode. And where a mistake costs little, such as in a container, `kode --dangerously-skip-permissions` runs everything and asks nobody, neither you nor a model: only your own `deny` and `ask` rules hold then. Files that you name in `permissions.deny_paths`, such as `.env`, stay unread: the sandbox hides them even from scripts. What you kept for yourself with a rule still comes to you, and a question that nobody answers within three minutes is refused, so the work goes on. A plan waits for fifteen, and then the work begins; a `/teamwork` run begins without you only within its usual budget and without the network.

A small accident does not end the night either. When the network is gone or the provider is down, kode waits and goes on where it was. When the quota of your plan is used up, it asks again until the next window begins. A key that is refused is tried again too, as a gateway may have its bad hour. Work that goes on by itself asks at least once an hour until that helps, and ends only when you say so or a limit that you have set is reached. It keeps the computer awake while agents work, and rings the terminal when a long turn is over or a question is open.

Say what has to be true in the end, and it goes on from turn to turn until it is:

```text
/goal check="go test ./..." all tests pass, also those of the new parser
```

kode runs that command itself after every turn, so "done" is not the word of the model. When something in it cannot pass for a reason outside the goal, the model has to show that, and the goal ends with the reason instead of code that was bent until it passed. Without a command the model has to go through the goal once more, point by point, before it counts. A build or a sub-agent that ends in the background begins the next turn by itself. Above the input box you see the turn, the time and the cost so far, and `/goal` lists every turn and what came of it. When you press `esc`, or the computer restarts in the night, the goal is still there: open the conversation again and `/goal resume` goes on with what is left of its turns and its money.

A goal has as many turns as it takes, and runs at full speed as long as it gets on. `/goal x20 usd=5 ...` allows at most twenty turns and five dollars. When it treads water — the check repeats earlier failures, the same files go back and forth, turns see nothing new, or the model only talks — kode tells it to go another way and waits longer and longer before each next turn, up to an hour, and never stops by itself; the line of the goal and `/goal` say why.

Before you trust the result, let somebody who did not write it try to break it: `/challenge` gives the changes to a sub-agent of its own, which tests them and runs real files from your machine through them, and passes on only what it could show. In our own trial, a YAML library that kode had written passed all 402 cases of the official suite and three reviews, and still refused 58 of 299 real files on the same machine. `/challenge` named the cause in six minutes, and after the repair it read them all. In CI, `kode -p "/challenge the commits since main"` does the same.

In the morning, `/recap` tells on one page what waits for you, what was done, what was refused and by whom, and what it cost. It reads what kode wrote down and asks no model. Did the second model refuse a command that should have run? `/recap allow 1` shows it to you, and with your yes exactly that command runs, once.

You need not wait to ask, either. What you type while kode works goes to it at the next step, and `/btw what is left?` is answered right away in a panel of its own, beside the work and without becoming part of it.

## You see every change, and can take it back

<p align="center">
  <img src="assets/readme/edit-approval.png" width="760" alt="kode asks before an edit: a box with the diff of internal/httpx/retry.go, removed lines in red and added lines in green, and the question 'Do you want to make this edit to retry.go?' with the answers yes, yes and allow all edits this session, and no and tell kode what to do differently.">
</p>

By default every edit shows its diff and waits. Press `esc` twice to rewind the files, the conversation or both to an earlier turn; that covers all that kode's file tools edited, deleted or moved, but not what a shell command did. Plans and diffs open in a viewer where you comment on single lines, and kode gets your comments. A repository you clone cannot change your provider, read your key or widen what is allowed.

## It works with code the way you do

- **Your language servers.** After every edit kode reads the diagnostics of `gopls`, `rust-analyzer`, Pyright or the TypeScript server, follows definitions and callers, and renames a symbol in every file as one change with one approval.
- **Programs that need a terminal.** Editors, notebooks, REPLs and installers that ask questions: kode starts them in a terminal of their own, reads the screen and types. Your rules for commands hold for what it types, too.
- **What was said is found again.** `ctrl+f` searches the conversation as you type, folded output included, and `loi` finds `lỗi` too. `/copy` puts the last answer, or one block of its code, on the clipboard, also over ssh and in tmux.
- **An alarm clock.** While a build or a deployment runs, kode ends its turn and costs nothing. It goes on at the time it has set, or the moment a line of the log says `ready` or `error`. The line under the box says when, and Ctrl+C takes it back.
- **Notebooks by the cell.** kode reads a Jupyter notebook with its outputs and pictures, and replaces, adds or removes single cells. You approve the code of the cell, not its JSON, and the rest of the file stays as it was, byte for byte.
- **It sees what you change beside it.** Edit a notebook or a file in your own editor and save: with your next message kode knows which cells or lines are others now, and looks there itself. Nothing is pasted.
- **`/study` teaches until you can do it alone.** One idea at a time, a picture or an example with numbers first, then something that you do yourself. kode runs your cell, and ticks off only what you have shown. `study/<topic>.md` keeps what sits and what is shaky, and the next day begins there.
- **A real debugger.** Breakpoints, stepping and variables in Go, Python, JavaScript, TypeScript and native programs. It can attach to a Go or native process of yours that is already running.
- **A browser of its own.** Your installed Chrome or Chromium, headless and with a fresh profile: it clicks through your page, reads the console and the requests, and takes screenshots.
- **Your other apps, if you want (experimental).** `/config` turns it off. Ask for something in an app that has no command line, and kode does it by steps: fill "Title" with this, press "Save", see whether it worked. It presses things by their names while the app stays behind your windows, so your mouse and keyboard remain yours. You let it into each app once in a session, in auto mode as well. Say yes for good, and it asks again only before what looks like deleting, sending or paying, which it tells by the names of things; or have it show you each list of steps first. When a window changes by itself in the meantime, kode stops. Terminals, browsers, password managers and password fields stay closed. It sees names, not effects: a button can do more than it says, and what a window shows goes to your model. **Still missing:** Linux, and Windows, where kode itself does not run yet. Only the adapter for macOS is written, as there was no other machine to try one on; the core is made for all three, and [a small window with its tests](internal/desktop/contract_test.go) says when an adapter is right, so help is welcome. Also missing on macOS: lists that open, date pickers, drag and drop, and apps that are web pages inside, such as Slack.
- **A fast index.** Checking a repository of 5,000 files for changes takes about 25.8 ms on an Apple M4. Outlines come from tree-sitter, search from full text and, if you want, embeddings.

Nobody pays for a tool that is not used: the model finds the terminal, the debugger and the browser when the work calls for them, and they are in no request before that. `/config` connects web search: Brave, Tavily or a SearXNG server of your own.

## Your model, your tools

Any OpenAI-compatible endpoint works, a model on `localhost` included. kode also speaks to DeepSeek, OpenAI's Responses API, Claude, Gemini, Vertex AI, Azure and Amazon Bedrock directly, or uses your ChatGPT plan without a key. DeepSeek's own API has done real work already. The other direct connections were written from the vendors' documentation and tested against local servers, not yet with a real account; if one fails for you, please open an issue.

`/model` shows what each of your providers really has. Type a few letters and it searches all of them: the same model stands there once for each provider, with its price, how much it remembers and whether it sees pictures. Enter uses it.

Use up to three of them at once, each from a provider of its own. The main model writes the code. A `strong` one makes the plans, and challenges and audits a `/teamwork` run: few requests that all others depend on. A `fast` one searches, does small chores and judges in auto mode. `s` and `f` in `/model` set them. When one cannot answer, the main model does its work and kode tries again ten minutes later. For the main model itself, `b` sets a backup: it takes over in the middle of the work when the provider is overloaded or refuses your key, says so, and hands back later.

`AGENTS.md`, `SKILL.md` skills with the scripts they bring, also those your other agents keep in `~/.agents/skills`, MCP servers as you wrote them for other clients, hooks and sub-agents of your own fit in as they are, and `kode -p` answers once for scripts and CI, with JSON that follows your schema and `--tools` to choose which tools the model gets. If you come from Claude Code, `/import` shows your skills and MCP servers there and takes over those you choose; keys move into `~/.kode/.env`, and skills cost no tokens until you call them.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/architecture-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/architecture-light.png">
    <img src="assets/readme/architecture-light.png" width="880" alt="Architecture diagram. Inside your machine: the terminal UI talks to the agent loop, which talks to the LLM client; only that one reaches a model provider outside the machine, which may be any OpenAI-compatible API, Claude, Gemini, Bedrock or a model on localhost. The agent loop uses the code index and memory, and sends tool calls through permissions to the tools. Tools send edits to language servers and commands to the OS sandbox. Settings, sessions, memory, artifacts and logs are in ~/.kode. Memory Zone, on a server of your own outside the machine, is optional and gets memory and code index only if you opt in.">
  </picture>
</p>

## More

The settings are in the commented [example configuration](application-config/config.example.yaml), the environment variables in [`example.env`](application-config/example.env). Contributors start with [`AGENTS.md`](AGENTS.md). Please report a vulnerability [privately](https://github.com/OplaTech-Studio/kode/security/advisories/new), not in a public issue.

kode is free software under the [MIT license](LICENSE).
