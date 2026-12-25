<p align="center">
  <img src="assets/readme/mascot.svg" width="320" alt="kode's axolotl pixel mascot: a pink axolotl with teal gills and a purple headband.">
</p>

<h3 align="center">One coding agent in your terminal, or twenty of them on one job.</h3>

<p align="center">
  kode solved the same tasks with 39 to 60% fewer prompt tokens than four other agents on the same model,<br>
  and its teams check their own work before you have to.
</p>

<p align="center">
  <a href="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml"><img src="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/OplaTech-Studio/kode" alt="Go version from go.mod"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/OplaTech-Studio/kode" alt="MIT license"></a>
</p>

<p align="center">
  <img src="assets/readme/swarm-board.png" width="880" alt="The board of a /swarm in kode's terminal. On top the goal, the cost and the tokens; then six tasks with their owners and what they wait for; then the six members, each with an axolotl of its own colour and what it is doing; then the activity, in which one member sends a finding to another and hands in its task with evidence.">
</p>

<p align="center"><sub>A team at work, on the board that <code>/swarm board</code> opens. This picture and the one of an edit further down show the real kode with a scripted model, so the token counts and prices in them mean nothing.</sub></p>

## What sets kode apart

- **Teams that check themselves.** Sub-agents for side work, `/swarm` for a job that splits, `/teamwork` for a project that has to be right. Everyone in a team who changes files does it in a git worktree of their own, and your checkout stays as it is until you apply the result.
- **It is easy on tokens.** 245k prompt tokens per solved task, against 402k to 608k for four other agents on the same model.
- **It works while you sleep.** Auto mode runs commands inside an OS sandbox and has a second model decide what would otherwise wait for you.
- **You keep the last word.** By default every edit and every command you have not allowed waits for your yes, and a deny rule always wins.
- **One file to install.** No Node, no Python, no daemon, no account with us.

## Install

kode runs on macOS and Linux, on arm64 and amd64. You need [Go](https://go.dev/dl/) and a C compiler:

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

## One session, many agents

### Sub-agents: the side work stays out of your conversation

A long search fills a conversation with files that you pay for again in every later request. kode hands it to an explorer on your fast model and gets back a summary. A `task` goes further: it edits and tests, in your checkout or in a worktree of its own, and takes follow-up questions afterwards, because it still has its conversation. You can open any of them while it works, write to it, or stop it.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/subagents-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/subagents-light.png">
    <img src="assets/readme/subagents-light.png" width="880" alt="Diagram of sub-agents. Your session sends a question to an explorer, which has read-only tools and the fast model, and gets a summary back. It sends a job to a task, which edits your checkout or works in a git worktree of its own, and gets a result back. What is in the worktree reaches your checkout when you apply it.">
  </picture>
</p>

### /swarm: a team that talks to each other

Give it a goal. Your session becomes the lead: it splits the work, puts the parts on a shared board and starts the members. Each has a role, a conversation and, if you like, a model of its own. They take tasks as these become ready, ask each other, send each other findings, and hand in evidence. The lead can run your tests on everything together before it reports.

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
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/teamwork-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/teamwork-light.png">
    <img src="assets/readme/teamwork-light.png" width="880" alt="Diagram of /teamwork. You approve a specification with requirements, forbidden paths and a budget. An orchestrator plans milestones and gives workers their tasks. For every milestone, workers hand in their work from git worktrees, kode runs the checks in the OS sandbox, and a critic, a challenger and an auditor review it. Faults go back to the workers, for two rounds by default, then kode asks you. A final audit judges every requirement again, and you get a report and a worktree with the result.">
  </picture>
</p>

A run stops at the budget you gave it in dollars, tokens and minutes. It is saved at every step, so after a crash it goes on where it was. Paths that you forbid are hidden from every agent, in the history of the repository too.

**Which one?** A sub-agent when the answer is all you need. `/swarm` when parts can be done side by side. `/teamwork` when independent checks are worth several times the tokens. For a small change, a plain session is the quickest and the cheapest.

### Agent View: every session on one screen

Start work, close the terminal, come back later. `kode agents` lists the sessions that go on in the background, with those that need you on top, and `/bg` sends the one you are in there, even in the middle of a turn.

```text
1 awaiting input · 1 working · 2 completed                        new: gpt-5 · default mode

  Needs input
› * api client retries   Should the API client retry on 429, or surface the error to the calle…  12m

  Working
  * dark mode toggle     Editing src/components/Settings.tsx                                       3m

  Completed
  · flaky checkout test  The test waited for a timer; it uses a fake clock now                    40m
  · cli flag docs        Updated 4 docs pages with the new CLI flags                               1h
```

In a git repository each of them starts in a worktree of its own, so they never overwrite each other's files or yours. Each is a process of its own too: one that crashes takes no other with it, and opening it starts it again from its transcript.

## Fewer tokens for the same work

The same model for every agent, six real tasks on two open source repositories, graded by hidden tests and checklists:

```text
Prompt tokens per solved task (lower is better)                     Cost     Passed

kode                   ████████████                   245k          $0.014   7/7
Codex CLI              ████████████████████           402k          $0.021   7/7
Qwen Code              ███████████████████████        460k          $0.035   7/7
Claude Code (via CCS)  █████████████████████████████  589k          $0.045   7/7
OpenCode               ██████████████████████████████ 608k          $0.022   5/7
```

The first request is 2.8k tokens, against 7.5k to 15.6k for the others. The beginning of every request stays the same for the whole session, so the provider's cache keeps hitting, and old tool output is pruned in batches, because every prune costs a cache miss. A server with many MCP tools need not cost you either: kode can keep their schemas out of the requests and look a tool up when it is needed.

<sub>Measured on 2026-12-17 with DeepSeek V4 Flash; a recording proxy read the token counts from the provider's own answers. The most important caveat: it was one run per task (two for one of them) and the tasks were short, so take it as an early signal. Long sessions are not measured yet, kode did not win every single task, and recall across sessions was its weak spot; that has been worked on since, but not measured again. Claude Code ran on DeepSeek through CCS (Claude Code Switch), not on Claude models.</sub>

## Leave it alone overnight

Auto mode is made for hours without you. Commands run in the sandbox of the operating system, Seatbelt on macOS and Landlock on Linux: they write only inside your project and its temporary directory, have no network unless it is approved, and cannot read your credential stores. When something would need your approval, your fast model reads the action, the reason and what you typed, and allows or refuses it at once. The agent hears why, and looks for another way. What you kept for yourself with a rule still comes to you, and a question that nobody answers within three minutes is refused, so the work goes on.

## You see every change, and can take it back

<p align="center">
  <img src="assets/readme/edit-approval.png" width="760" alt="kode asks before an edit: a box with the diff of internal/httpx/retry.go, removed lines in red and added lines in green, and the question 'Do you want to make this edit to retry.go?' with the answers yes, yes and allow all edits this session, and no and tell kode what to do differently.">
</p>

By default every edit shows its diff and waits. Press `esc` twice to rewind the files, the conversation or both to an earlier turn; that covers all that kode's file tools edited, deleted or moved, but not what a shell command did. Plans and diffs open in a viewer where you comment on single lines, and kode gets your comments. A repository you clone cannot change your provider, read your key or widen what is allowed.

## It works with code the way you do

- **Your language servers.** After every edit kode reads the diagnostics of `gopls`, `rust-analyzer`, Pyright or the TypeScript server, follows definitions and callers, and renames a symbol in every file as one change with one approval.
- **A real debugger.** Breakpoints, stepping and variables in Go, Python, JavaScript, TypeScript and native programs. It can attach to a Go or native process of yours that is already running.
- **A browser of its own.** Your installed Chrome or Chromium, headless and with a fresh profile: it clicks through your page, reads the console and the requests, and takes screenshots.
- **A fast index.** Checking a repository of 5,000 files for changes takes about 25.8 ms on an Apple M4. Outlines come from tree-sitter, search from full text and, if you want, embeddings.

The debugger and the browser are off until you turn them on, so that nobody pays for tools they do not use.

## It remembers

kode keeps decisions, conventions and traps in a memory graph on your machine and searches it by itself at the start of a session. A fact that changes is superseded, never silently overwritten. Connect it to [Memory Zone](https://github.com/OplaTech-Studio/memory-zone), a memory server you host yourself, and what you taught it once is there on every machine, in every clone, and for other agents over MCP.

<p align="center">
  <img src="assets/readme/memory-graph.png" width="880" alt="kode's /memory graph in the terminal: a 3D braille graph of a project's memory, with local facts, facts synced from Memory Zone and entities known to both marked differently, plus the legend, the node count and the selected entity's facts.">
</p>

## Your model, your tools

Any OpenAI-compatible endpoint works, a model on `localhost` included. kode also speaks to DeepSeek, OpenAI's Responses API, Claude, Gemini, Vertex AI, Azure and Amazon Bedrock directly, or uses your ChatGPT plan without a key. DeepSeek's own API has done real work already. The other direct connections were written from the vendors' documentation and tested against local servers, not yet with a real account; if one fails for you, please open an issue.

`AGENTS.md`, `SKILL.md` skills, MCP servers, hooks and sub-agents of your own fit in as they are, and `kode -p` answers once for scripts and CI, with JSON that follows your schema.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/architecture-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/architecture-light.png">
    <img src="assets/readme/architecture-light.png" width="880" alt="Architecture diagram. Inside your machine: the terminal UI talks to the agent loop, which calls the LLM client; the LLM client streams from a model provider outside the machine. The agent uses the code index and memory, and sends tool calls through permissions to the tools. Tools send edits to language servers and commands to the OS sandbox. State lives in ~/.kode. An optional self-hosted server, outside the machine, receives opt-in sync.">
  </picture>
</p>

## More

The settings are in the commented [example configuration](application-config/config.example.yaml), the environment variables in [`example.env`](application-config/example.env). Contributors start with [`AGENTS.md`](AGENTS.md). Please report a vulnerability [privately](https://github.com/OplaTech-Studio/kode/security/advisories/new), not in a public issue.

kode is free software under the [MIT license](LICENSE).
