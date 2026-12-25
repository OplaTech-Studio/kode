<p align="center">
  <img src="assets/readme/mascot.svg" width="320" alt="kode's axolotl pixel mascot: a pink axolotl with teal gills and a purple headband.">
</p>

<h3 align="center">About half the tokens per solved task. Nothing runs without your say-so.</h3>

<p align="center">
  Edits and commands wait for your <code>y</code>, unless a mode or allow rule you set says otherwise.<br>
  Commands the model runs go through your rules and an OS sandbox. Works with any OpenAI-compatible model.
</p>

<p align="center"><sub>Against Codex CLI, OpenCode, Qwen Code and Claude Code on the same model, in a preliminary benchmark on real repositories. <a href="#benchmark-against-other-coding-agents">How it was measured</a>.</sub></p>

<p align="center">
  <a href="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml"><img src="https://github.com/OplaTech-Studio/kode/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="https://github.com/OplaTech-Studio/kode/releases/latest"><img src="https://img.shields.io/github/v/release/OplaTech-Studio/kode?sort=semver" alt="Latest release"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/OplaTech-Studio/kode" alt="Go version from go.mod"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/OplaTech-Studio/kode" alt="MIT license"></a>
</p>

## At a glance

Same model for every agent (DeepSeek V4 Flash through NanoGPT), six real tasks on gorilla/mux and more-itertools, graded by hidden tests:

```text
Prompt tokens per solved task (lower is better)

kode                   ████████████                   245k
Codex CLI              ████████████████████           402k
Qwen Code              ███████████████████████        460k
Claude Code (via CCS)  █████████████████████████████  589k
OpenCode               ██████████████████████████████ 608k
```

| | kode | Codex CLI | OpenCode | Qwen Code | Claude Code (via CCS) |
| --- | --- | --- | --- | --- | --- |
| Tasks passed | **7/7** | 7/7 | 5/7 | 7/7 | 7/7 |
| Cost per solved task | **$0.014** | $0.021 | $0.022 | $0.035 | $0.045 |
| First request (system prompt and tools) | **2.8k tokens** | 8.2k | 7.5k | 15.6k | 12.3k |

<sub>Preliminary: one run per task (two for go-bug), 2026-12-17. Long sessions are not measured yet, and in this run recall across sessions is where kode was behind; see the <a href="#benchmark-against-other-coding-agents">full benchmark</a>. Claude Code ran through CCS (Claude Code Switch) on DeepSeek, not on Claude models.</sub>

## Why kode

- **Sends less.** About half the prompt tokens per solved task of Codex CLI, OpenCode, Qwen Code and Claude Code on the same model (245k against 402k to 608k), and the lowest cost per solved task ($0.014 against $0.021 to $0.045). Its first request is 2.8k tokens against 7.5k to 15.6k. A frozen prompt prefix keeps the provider's cache hitting, old tool output is pruned in batches, and `/compact` summarizes when the window fills.
- **Runs only what you allow.** In the default mode every edit and command waits for your `y`; accept edits, auto and allow rules are switches you flip yourself, and deny rules always win. Commands the model runs go through your deny, ask and allow rules and then an OS sandbox (Seatbelt on macOS, Landlock on Linux): writes stay in the worktree, network stays off unless you approve it.
- **Bring your own model.** Any OpenAI-compatible endpoint over HTTP and SSE: OpenAI, a gateway, or a model on `localhost`.
- **Knows the repository.** A fast change scan, tree-sitter outlines, full-text and optional embedding search, and LSP diagnostics after every edit.
- **Remembers.** Sessions resume, `AGENTS.md` and `MEMORY.md` load into context, and a local temporal memory graph keeps facts across sessions.
- **Installs as one file.** No Node or Python, no daemon; indexing and language servers start after the prompt appears.

## Better together: kode + Memory Zone

kode remembers on its own. Connect it to [Memory Zone](https://github.com/OplaTech-Studio/memory-zone), a self-hosted memory server from the same team, and it remembers **everywhere**: every machine, every clone, every worktree, and every other agent you use. `/memory graph` shows both sides in one picture, facts kode learned on this machine next to facts that came from the server:

<p align="center">
  <img src="assets/readme/memory-graph.png" width="880" alt="kode's /memory graph in the terminal: a 3D braille graph of a project's memory, with local facts, facts synced from Memory Zone and entities known to both marked differently, plus the legend, the node count and the selected entity's facts.">
</p>

- **Teach once, use everywhere.** Conventions you teach kode in one session reach a new session on another machine, a fresh clone, or Claude Code, Cursor and Codex CLI through Memory Zone's MCP endpoint.
- **Connect once.** Every repository you open uses the server from then on, and one line at the start says so. kode asks only when a checkout turns into another project, or before it uploads source code.
- **Recall without asking.** The first message of every session, and the goal of every `/swarm` and `/teamwork`, searches memory automatically, local and synced facts alike.
- **Saves on its own.** The agent keeps decisions, conventions and traps as it works, and what a teamwork run decides is kept when a milestone passes.
- **Offline first.** The local graph stays the source of truth; writes queue and sync in the background, so kode keeps working when the server is down.
- **Find code by meaning.** With the remote code index on, `semantic_search` adds hybrid semantic and keyword ranking from the server.

Turn it on with three lines in `~/.kode/config.yaml`, with the server's API key in `~/.kode/.env` as `KODE_REMOTE_API_KEY`:

```yaml
remote:
  mode: sync
  url: https://memory.example.com
```

How the server works, how to deploy it and its web dashboard are in the [Memory Zone repository](https://github.com/OplaTech-Studio/memory-zone).

## Demo

<p align="center">
  <img src="assets/readme/session.png" width="880" alt="kode fullscreen session. After running go test in the sandbox, kode explains the fix to Backoff: two bullet points on why the delay grew and overflowed, a Go code block with the clamped version, a before and after table of delays per attempt, and a token line showing input, cached and output tokens.">
</p>

<table>
  <tr>
    <td width="50%"><img src="assets/readme/edit-approval.png" alt="An edit_file approval prompt in kode: a unified diff of internal/httpx/retry.go with removed lines in red and added lines in green, followed by 'apply this edit? [y]es / [a]ccept edits this session / [n]o'."></td>
    <td width="50%"><img src="assets/readme/scrollback-pill.png" alt="The conversation scrolled up in the fullscreen renderer: the applied edit, a bash approval prompt for 'go test ./...' with the reason 'go is not in allowlist', the passing test run, and a 'Jump to bottom' pill above the input box."></td>
  </tr>
  <tr>
    <td>Every edit shows its diff and waits for <code>y</code>, <code>a</code> or <code>n</code>.</td>
    <td>Scroll back with the wheel or PgUp; the pill takes you to the newest output.</td>
  </tr>
</table>

<sub>Recorded with the real kode binary in a pseudo-terminal, against a scripted local OpenAI-compatible server. The token counts in the screenshots come from that script, not from a real model.</sub>

## Install

**With Go** (the toolchain named in [`go.mod`](go.mod) and a C compiler, because the tree-sitter grammars are C):

```sh
go install github.com/OplaTech-Studio/kode/cmd/kode@latest
```

A `CGO_ENABLED=0` build still works; code outlines then fall back to `go/ast` plus regular expressions.

**Release binaries** for macOS and Linux (arm64 and amd64) are on the [releases page](https://github.com/OplaTech-Studio/kode/releases). Each archive holds the `kode` binary, and `checksums.txt` lists their SHA-256 sums. Linux binaries are static.

```sh
# example: macOS on Apple silicon; replace <version> with a release tag such as v0.1.0
curl -LO https://github.com/OplaTech-Studio/kode/releases/download/<version>/kode_<version>_darwin_arm64.tar.gz
tar -xzf kode_<version>_darwin_arm64.tar.gz
sudo install kode /usr/local/bin/kode
```

**From a clone**, to follow `main` or hack on kode:

```sh
git clone https://github.com/OplaTech-Studio/kode
cd kode
make build                         # writes ./bin/kode, stamped with the git version
ln -s "$PWD/bin/kode" ~/.local/bin/kode   # optional: every later `make build` is picked up at once
```

Then run `kode init` once to pick a provider and model (see [Quick start](#quick-start)).

## Quick start

```sh
kode init        # pick a provider, model and API key; also runs on first start
cd your-project
kode             # interactive session
kode "why does TestRetry flake?"   # start a session with a first message
kode -p "summarize internal/agent" # answer once and exit
git diff | kode -p "review this"   # piped text is attached as data
kode agents      # several sessions in the background, on one screen
```

`kode init` offers the providers of `/provider`, lists the models of the one you pick, writes `~/.kode/config.yaml` and keeps the key in `~/.kode/.env`. Inside a session, `/setup` runs the same wizard and `/doctor` checks the provider, the sandbox and the tools. When you quit, kode prints `kode --resume <id>` to pick the session up again.

| Key | Does |
| --- | --- |
| `/` | commands and skills |
| `@` | mention workspace files and directories (`@file.go#L10-20`) |
| `!` | bash mode: run a shell command yourself |
| `?` | list the shortcuts (on an empty input) |
| `shift+tab` | cycle mode: default, accept edits, auto, plan |
| `enter` / `shift+enter` | send / new line (`\` then `enter` works in any terminal, tmux included) |
| `up` / `down` | move in the command menu, edit messages queued during a turn, or browse input history |
| `enter` / `esc` | while editing a queued message: put it back (dropped when emptied), or undo the edit |
| `ctrl+x` | send the oldest queued message into the running turn (fullscreen) |
| `ctrl+r` | search earlier prompts in this project |
| `ctrl+t` | toggle or show the todo list |
| `ctrl+v` | paste an image from the clipboard |
| `esc` | close the command menu, or leave bash mode |
| `esc esc` | rewind code and/or conversation (`/rewind`) |
| `↓` in the empty box | the sub-agents and the board of a team (fullscreen): `enter` opens one to read and message it, `x` stops it |
| `ctrl+o` | show the model's last thinking, which is folded to one line, and what the last sub-agents did |
| `←` `←` in the empty box | move the session to the background and list every background session |
| `ctrl+c` | clear the input, or stop the running turn |
| `wheel`, `pgup` / `pgdn` | scroll the conversation (fullscreen) |
| `ctrl+home` / `ctrl+end` | jump to the top or the bottom (fullscreen) |
| `ctrl+l` | redraw the screen |
| `ctrl+z` | suspend; `fg` brings the session back |

Built-in commands: `/help`, `/clear`, `/compact`, `/model`, `/effort`, `/cost`, `/doctor`, `/init`, `/permissions`, `/memory`, `/artifacts`, `/agents`, `/swarm`, `/teamwork`, `/bashes`, `/bg`, `/diff`, `/loop`, `/worktrees`, `/resume`, `/rename`, `/fork`, `/export`, `/rewind`, `/lsp`, `/debug`, `/mcp`, `/config`, `/mascot`, `/setup`, `/quit`.

## Features

### Terminal UI

- Fullscreen renderer by default: alternate screen, input pinned at the bottom, wheel and PgUp scrolling, a "Jump to bottom" or "N new messages" pill while you read back, drag to select and copy.
- Classic inline renderer that uses your terminal's own scrollback: `/config`, or `KODE_NO_FLICKER=0` for one run.
- Suggested messages: after a turn the empty input box offers what you will likely send next, and `tab` or `→` takes it. Each is a request with the whole conversation, so by default kode asks only while the provider's prompt cache makes that cheap; never in plan mode, during `/loop` or with `-p`. `/config`, `ui.prompt_suggestions: off` or `KODE_PROMPT_SUGGESTIONS=false` turns them off, `on` asks after every turn.
- Live task checklist (`todo_write`) persisted with the session: pinned above the input box during a turn in fullscreen (`ctrl+t` to toggle) until a new turn begins with all of it done, printed on change in classic.
- Streaming markdown: headings, lists, tables, fenced code with highlighting, diffs.
- Inline images in kitty-protocol terminals and iTerm2, and OSC 8 hyperlinks where the terminal supports them.
- `@` file and directory mentions with fuzzy autocomplete, optional `#L10-20` line ranges, and automatic read-before-edit tracking.

### Safety: sandbox and permissions

- Four modes on `shift+tab`, or `--permission-mode` and `permissions.default_mode`:

  | Mode | File edits | Commands the model runs |
  | --- | --- | --- |
  | default | ask | ask |
  | accept edits | run | ask |
  | auto | run | run inside the OS sandbox, in the background too; a second model decides about network access, risky options and what else the sandbox cannot contain; refuse paths outside the workspace that you did not name |
  | plan | no edits | ask |

- Auto mode is made to run for hours without you. Where the policy would ask, the `fast` model (the main one if none is set) reads the action, the reason and what you typed in the session, and allows or refuses it at once; the agent gets the reason and looks for another way. Files, tool results and the agent's own words are not shown to it as instructions, and it costs a few hundred tokens. What you kept for yourself with an ask or deny rule or a hook still comes to you, as does the fourth question after three refusals in a row and any that the model cannot answer. If nobody answers for 3 minutes (`permissions.auto_wait`, `0s` to wait for ever) it is refused, and kode does not ask again until you press a key. `kode -p --permission-mode auto` works the same way, but refuses instead of asking.
- A turn ends after 1000 steps (`--max-steps`), after 5 million input tokens (`agent.max_turn_input_tokens`, where tokens from the provider's cache count only for their share of the price), when the same call gives the same result ten times in a row, or at `--max-budget-usd`.
- `--add-dir ../lib` (repeatable; `permissions.add_dirs` in `~/.kode/config.yaml` for every session, never a project's `.kode.yaml`) opens a directory outside the worktree to the same tools under the same modes, deny rules, checkpoints and sandbox. kode refuses one that holds the workspace, such as your home directory, or anything the sandbox hides, such as `~/.ssh`. A session resumed without the flag no longer has the directory, its `AGENTS.md` files are not loaded, and a sub-agent in a worktree of its own still edits the added directory itself.
- `deny_commands`, `ask_commands` and `allow_commands` rules match command prefixes after the shell command is parsed. `--allow "go test"` adds a rule for one run. With a deny or ask rule or `deny_paths` set, auto mode also asks before code the rules cannot read (interpreters, `make`, scripts, `sed` and `awk` programs that can run a command). That list cannot be complete: test runners, package scripts and options such as `tar --to-command` run commands the rules never see, and only the sandbox contains them.
- Model-run shell commands and project hooks run in Seatbelt (macOS) or Landlock (Linux): writes only inside the worktree and a project tmp dir, no network unless you approve it, and credential stores and shell histories under your home directory unreadable.
- Commands run in `zsh` without startup files; on a machine without it kode uses `bash`, then `sh`, and `/doctor` names the one in use.
- `!` bash mode is for you: the command runs unsandboxed as you, and its output joins your next message.

### Context and caching

- ReAct loop over a frozen prompt prefix (system prompt, sorted tools, skills summary, root `AGENTS.md`, `MEMORY.md`) captured once per session, so every turn can hit the provider's prompt cache.
- Old tool output is pruned in batches at budget thresholds rather than every turn, so a prune costs one cache miss.
- `/compact` summarizes the conversation with the compact model when the window fills; `/cost` shows tokens and cost so far, and with DeepSeek the money left on your account.
- Sub-agents: `explore_codebase` searches in a read-only sub-agent with its own context; `task` delegates work and can run in its own git worktree, with language servers and the debugger as in your checkout (servers that can run repository code start there only if you trusted the project for them before). Its result names the files the task changed with its file tools, whatever its answer claims, and the model can send a finished task a follow-up (`resume`): it still has its conversation and its worktree, until `/clear`, `/resume` or the end of the session. With `agent.background_tasks: true` the model may let a read-only task, or one in its own worktree, go on in the background, at most three at a time: `/bashes` lists and stops them, the result reaches kode with its next request, and a call that would need your approval is refused instead of asked. `/clear`, `/resume` and leaving kode stop them; `/rewind` and `/fork` let them go on. A sub-agent cannot start another. In fullscreen, `↓` in the empty input box lists the sub-agents that run and the latest that ended: `enter` opens the conversation of one, where what you type goes to it after its current step, `x` stops it and nothing else, and `esc` goes back. kode is told what you said to it, or that you stopped it. Every sub-agent is held to `agent.max_turn_input_tokens`, and all sub-agents of one turn together to three times that. A worktree with changes, commits, or files that git ignores among those the task wrote is kept: `/worktrees` shows its diff, where you can comment on lines for kode to read, and then applies it to your checkout as uncommitted changes, takes its commits (`git cherry-pick`) or removes it. What does not fit changes nothing.
- A main model and a fast model, with `/model` to switch between the choices you list in config, and `models.main.fallbacks` for the ones that take over when its provider stays overloaded or broken (while the conversation holds images, only those with `vision: true`).

### Background sessions

`kode agents` shows independent sessions that go on without a terminal. Each line you send there starts one; those that need you are on top.

```text
1 awaiting input · 1 working · 2 completed                        new: gpt-5 · default mode

  Needs input
› * api client retries   Should the API client retry on 429, or surface the error to the calle…  12m

  Working
  * dark mode toggle     Editing src/components/Settings.tsx                                       3m

  Completed
  · flaky checkout test  The test waited for a timer; it uses a fake clock now                    40m
  · cli flag docs        Updated 4 docs pages with the new CLI flags                               1h
──────────────────────────────────────────────
› describe a task for a new session
──────────────────────────────────────────────
enter to open · space to reply · ctrl+x to stop · ? for shortcuts
```

- `space` shows what a session asks, says or uses, and takes a reply: the number of an answer, or text. What asks for permission is only answered in the session itself, which `enter` opens and `←` in its empty input box leaves again. `←` or `ctrl+d` in an open question or permission leaves it open, for later. `?` lists the other keys: pin, rename, reorder, group by directory, and filters (`s:working n:login o:fixed`).
- A session started in a git repository works from the start in a worktree of its own, made from the current commit, so sessions never overwrite each other's files or yours. It says after a turn where its changes are; `/worktrees` in the repository shows and applies them. Outside git, and for the repositories in `agents.in_place`, it works in the directory itself and says so.
- `kode --bg "<prompt>"` starts one from the shell (`--name`, `--model`, `--permission-mode` and the limits `--max-steps`, `--max-budget-usd`, `--max-input-tokens`, `--max-output-tokens`, `--max-time`), and `kode attach`, `logs`, `stop`, `respawn` and `rm` take its id or name. `kode agents --json [--all]` is for scripts and status bars.
- `/bg [instruction]` moves the session you are in to the background, also in the middle of a turn: it goes on from the step it is at. Background commands, tasks, a `/loop`, a team and a teamwork run cannot move, so kode names them and asks first. In a session that is there already, `/bg` goes back to where you came from, and an instruction is its next message.
- There is no daemon. Every session is a process of its own, so one that crashes takes no other with it, and it shows as stopped instead of working. Opening it or a reply starts it again from its transcript, and each reply arrives exactly once. `kode respawn <id>` also goes on with the turn it was in, and does the step under way anew; it is what you need after you replaced kode with another version, too. Only `/stop`, `kode stop` and `ctrl+x` end a turn, a logout does not. After a `kill -9`, a command that the session ran goes on by itself, as in any kode, so it can be there twice when its step is done anew. The process of a session that has waited for an hour ends by itself (`agents.idle_exit`), and comes back the same way.
- At most `agents.max_running` sessions (4) are in a turn at once, and the others wait in a queue. Sub-agents and commands that go on after a turn are work of the session: it is not done before they are, its limits end them, and it keeps its place while sub-agents ask the model. A session that reaches one of its limits asks the model nothing more, says which one, and `/limits cost=2` raises it.
- The first session in a project asks whether you trust its files, and without a terminal `kode --bg` fails with `Workspace not trusted`. A session starts in the permission mode you would get there, and never comes back in a more permissive one; auto mode has to be named or confirmed for it.
- `ctrl+x` stops a session and, pressed again, takes it off the list. Its conversation stays for `kode --resume`, and so does its worktree while there is work in it.

### Files

- `edit_file` changes several places of a file in one call, all or none, or every occurrence with `replace_all`, in one approval dialog.
- `delete_file` and `move_file` go through the same permissions as an edit, and `/rewind` brings the file back, which it cannot do after a shell `rm` or `mv`.
- `read_file` also shows images (to a model with `vision: true`), the cells and outputs of Jupyter notebooks, and the text of PDFs. PDFs need `pdftotext` (poppler) and are parsed inside the OS sandbox.

### Code intelligence

- Worktree change scan: `stat` first, SHA-256 only for files whose metadata changed.
- Tree-sitter outlines and chunks for Go, Rust, Python, JavaScript, TypeScript, Bash, Java, C and HCL (Terraform). C++, C#, Kotlin, Swift, PHP and Ruby are outlined by patterns instead, because their grammars would add up to 5.5 MB each to the binary.
- Search with SQLite FTS5 (BM25) and optional embeddings, fused with reciprocal rank fusion.
- Language servers after each edit: `gopls` starts automatically; `vtsls` or `typescript-language-server`, `pyright-langserver` and `rust-analyzer` start after you trust the project. `lsp.servers` in `~/.kode/config.yaml` adds a server for another language, or replaces a built-in one of the same name; it also needs a trusted project, and a project's `.kode.yaml` cannot name one:

  ```yaml
  lsp:
    servers:
      c:
        command: clangd
        args: ["--log=error"]            # optional
        extensions: [".c", ".h"]
        project_files: ["compile_commands.json"]  # optional: changes to them reach the server
        # also optional: language_id, init_options
  ```
- `lsp_query` asks them for definitions, references, implementations, types and documentation, callers and callees, the symbols of a file or of the project, and diagnostics. `lsp_edit` lets them rename a symbol in every file that uses it, or apply one of their fixes and refactorings, as one change: one approval with the diff of every file, all files or none, undone by `/rewind`.
- Debug Adapter Protocol, with the `debug` tool pack on (`debug_start`, `debug_attach`, `debug_break`, `debug_continue`, `debug_step`, `debug_stack`, `debug_eval`, `debug_stop`) for Go (Delve), Python ([debugpy](https://github.com/microsoft/debugpy)), JavaScript and TypeScript ([js-debug](https://github.com/microsoft/vscode-js-debug)) and native binaries from C, C++, Rust or Swift (`lldb-dap`). kode uses the debugger you have installed: `dlv`, `debugpy-adapter` (`pipx install debugpy`) or `python3` with debugpy, `js-debug-adapter` or `js-debug` (a script on `PATH` with `exec node /path/to/js-debug/src/dapDebugServer.js "$@"` does), and `lldb-dap` from Xcode or LLVM. It runs inside the OS sandbox after project and adapter trust, has conditional breakpoints, logpoints (a message printed instead of a pause) and exception breakpoints, pins the stop location and top locals above the input box while paused, and inspects or stops sessions from `/debug`. `debug_attach` debugs a Go or native process of yours that is already running, and lets it go on when the session ends.

### Memory

- An answer that breaks off is asked for again, up to three times in all, and a provider that answers 429 or 5xx up to ten times over about a minute; the line above the input says why kode waits. With `--output-format stream-json`, whose text is out already, a broken answer still ends the run.
- Sessions are saved per project: `/resume` picks one, `kode --resume <id>` or `kode --resume` (latest) reopens it. `--resume` goes on in the permission mode the session was in, unless `--permission-mode` names one. `/rename` gives the session a name that both take instead of the id. `/resume search <words>` finds sessions by what you and the model wrote in them (not by tool output), and `/resume delete` removes one for good, with its checkpoints. The text of a removed session is taken out of the database; the prompts you typed stay in the input history, which all sessions share. Do not delete a session while another kode has it open: its file snapshots for `/rewind` go too.
- `/fork` goes on in a new session, from here or from before a turn you pick; the session you leave stays as it was, and so do the files. Not while a team is open, which belongs to its session.
- `/export` writes the conversation to a new Markdown file, or to JSON with `/export talk.json`. The keys kode holds and other text that looks like a secret are left out.
- Turn checkpoints and `/rewind` (or `esc esc` on an empty input): undo file edits, deletes and moves, rewind the conversation, or both, with a diff summary and shell-modification detection before restoring. Checkpoints are capped at 200 MiB per session and, per project, at the 20 most recent sessions, 30 days and 1 GiB.
- `AGENTS.md` at the root is part of the prefix; nested `AGENTS.md` files are attached when the agent works in that directory, without touching the prefix. `/memory` shows, adds to or clears the notes pinned in `MEMORY.md`; what the model wants to pin there, you approve line by line, and with `kode -p` it takes `--pin-memory`.
- `/diff` shows the uncommitted changes of the checkout, new files included, and `/diff session` what kode's file tools changed in this session (also outside a git repository; what a shell command changed is only in `/diff`). The git commands that kode runs for this and for the worktrees of tasks (git 2.31 or later) never fetch, and run no hook, filter, merge driver or signing program that the repository's own git config names; those in your own settings, such as Git LFS, do run. Comment on lines there, and kode gets the comments with your next message.
- `/review` reviews the staged changes, a branch, or a pull request (`/review 47`, or its address) and changes nothing; it also works in plan mode and as `kode -p "/review 47"`. kode reads the pull request with your `gh`, which has to be installed and signed in.
- `/commit` commits the current changes with a message like those before it. `/pr` prepares the branch, title and text of a pull request and ends with one `!` command for you to send: commands of the model run in the sandbox, which hides your SSH keys and your GitHub sign-in, so they can neither push nor open a pull request.
- These three are skills that come with kode. A skill of yours or of the repository with the same name takes their place, and the model does not see them unless you run them.
- `/loop 10m x6 is the build green?` sends a prompt, or a command such as `/review 47`, again and again while the session is open: at once, then 10 minutes after each run is over, six times in all (10 when you give no number). Runs never overlap, what you type goes first and stays in the box while a run is on, and Ctrl+C, `/loop stop`, a failed run, `/clear` or `/resume` ends it. Images in the prompt go with every run, and `!` commands are refused. A run that was due while the computer slept comes once, when it wakes. Every run costs like a message you type; start kode with `--max-budget-usd` to put a ceiling on that.
- `/init` surveys the repository to create or improve `AGENTS.md` (and `CLAUDE.md` pointing to `@AGENTS.md` when absent) through normal diff review and approval.
- A local temporal memory graph in SQLite keeps the facts the agent records; a fact is superseded or invalidated, not silently overwritten.
- Optional sync with a self-hosted server (`remote.mode: sync`). Local state stays the source of truth, so kode keeps working offline.

### Artifacts and plan approval

- The agent saves plans and reports as artifacts under `~/.kode`, never sent anywhere. `/artifacts` lists them (plans offer open, approve and reject; media is grouped), `p` previews, `ctrl+g` opens one in `$VISUAL` or `$EDITOR` and saves your edit as a new revision.
- The viewer renders the Markdown full screen with a line cursor: select lines with `shift+↑/↓` or a mouse drag, `c` to comment, `]`/`[` to jump between threads, `v` for revisions. Comments reach the agent with your next message.
- In plan mode the agent writes its plan as an artifact and calls `plan_submit`, which opens the viewer: approve and continue with auto-accepted edits, auto mode or per-edit approval, reject with a reason, or send your comments as requested changes. The classic renderer prints the plan with line numbers and asks in a dialog.

### Extensibility

- Markdown skills: a `SKILL.md` in `~/.kode/skills/`, `.kode/skills/` or a configured directory becomes `/<name>`.
- Teams: `/swarm <goal>` makes the session the lead of a team, in a new session that goes on with the conversation. The lead puts tasks on a shared board and starts members (three to five as a rule), each an agent with a conversation, a role and, if you like, a model of its own. A task that depends on others waits for them; a ready one goes to its owner or to a member with nothing to do, and never to two. Members write to each other and to the lead, whose mail wakes the session when all of them are done, or at once when one asks or is stuck, so nothing is spent on waiting. A member that changes files works in a git worktree of its own, only on the paths it owns, where its commands can neither commit nor move a branch or a tag, and what it hands in with a finished task reaches the others before their next one (files that git ignores stay in its worktree, which is then kept); nothing is committed and your checkout stays as it is until you take the result with `/worktrees`. Before it ends the team, the lead can look at all that was handed in and run your tests on it, in a sandbox and in a copy of its own. In fullscreen the board is pinned while the team works, and `↓` lists the members to read, message (it goes to that one alone) or stop. `/swarm status` shows members, tasks and what was used, `/swarm stop [member]` ends one or all. The board, the mail and all conversations are in the project's `state.db`: after kode ended, or was killed, `kode --resume` brings the team back, and it waits for `/swarm resume`. Limits are under `team:` in `~/.kode/config.yaml`, or in front of the goal: `/swarm members=2 usd=1 minutes=30 <goal>`. They count what the lead and the members send, but not the `task` and `explore_codebase` sub-agents of the lead; `minutes` are those in which kode has the team at work, not the ones in between; `usd` needs the price of each model, or a provider that says what a request costs. At a limit the team ends, you are told who was at which task, and the lead sums up. A team costs several times what one agent does; use it for work that splits into parts, such as a review from several angles.
- Teamwork: `/teamwork <goal>` is for a project that takes hours and has to be right. The agent asks what it needs and writes a specification: requirements with the command or the check that proves each, what is out of scope, paths nobody may touch, and a budget of money, tokens and minutes. Nothing runs before you approve it, and what you approve with says how the run asks: in auto mode its agents work unasked in their worktrees and in the OS sandbox. Paths that the specification forbids are hidden from every agent, in all checkouts of the repository and in its history too (so git shows none there), but not in other clones; only a command of the specification that names one gets it. After that kode, and no model, decides what comes next: an orchestrator plans milestones, explorers look things up, and workers change only the paths they own, in git worktrees of their own. kode runs the commands of a milestone itself, in the OS sandbox and on the combined result, and a critic, a challenger and an auditor that saw none of the work review it; blocking findings go back to the workers, twice at most, and what is still wrong then goes to you. At the end another auditor judges every requirement and the report names the evidence, the open points, the refused attempts and the cost. The run works beside the session and is saved at every step: after a crash or `/quit`, `/teamwork resume` goes on where it was. `/teamwork status`, `pause`, `raise usd=<n> minutes=<n>` for more budget, `accept <reason>` for a milestone that did not pass, `revise <what>` for a new version of the specification, which you approve again, and `cancel`. The result stays in a worktree for `/worktrees`; nothing is committed, pushed or opened as a pull request.
- Board: `/swarm board` and `/teamwork board` show the team over the conversation, in fullscreen and also in the middle of a turn; `↓` in the empty box lists the board too. It has the tasks with their owners and what they wait for (for teamwork the milestones, and how far each is in explore, work, checks, critic, challenger and auditor), the members, and everything they said and did as one list that follows what comes in. `tab` goes to the next pane, `enter` opens the agent that is highlighted and `esc` comes back, `space` reads a long message over the whole page, `ctrl+f` keeps the activity of one agent, `ctrl+x` stops one, and `?` lists the keys. `ctrl+s` shows the tasks of a swarm as a kanban board, in a terminal of 100 columns or more, and kode keeps that choice (`team.board: kanban` in `~/.kode/config.yaml`). The board is for looking: agents move their tasks themselves, and what you type goes to the lead. A question or a permission shows over it at once. On a tall terminal every member has an axolotl of its own, which types, thinks or sleeps as it does.
- Which one: a sub-agent for a question whose answer is all you need, `/swarm` for parts that can be done side by side by agents that talk to each other, `/teamwork` when a specification, milestones and independent checks are worth several times the tokens. For a small change, an ordinary session is the cheapest and the quickest.
- Custom sub-agents: Markdown definitions in `~/.kode/agents/*.md` and trusted `.kode/agents/*.md` expose narrowed `task` sub-agents (tool allowlist, model role or configured choice, `read_only`, `max_steps`), managed and edited via `/agents`.
- Web fetching (`web_fetch`): reads documentation and API pages over HTTPS, converts HTML to Markdown, refuses private-network redirects and DNS rebinding, tags content as untrusted, and asks per domain (listed in `/permissions`).
- Opt-in web search (`web_search`): queries SearXNG, Brave Search, or Tavily when `web.search` is set in `~/.kode/config.yaml`, under the same per-domain permissions.
- Tool packs: `tools.packs` in `~/.kode/config.yaml` chooses the groups of tools the model is offered besides `core`: `web` and `artifacts` are on by default, `browser` and `debug` are off, because every offered tool's schema goes with every request. `packs: ["web", "artifacts", "browser", "debug"]` turns all of them on, a project's `.kode.yaml` can only leave packs out, and `/doctor` shows what is on. `tools.deferred: ["mcp"]` (also `browser`, `debug`) keeps even the schemas of offered tools out of the requests: the model finds them with `tool_search` and calls them with `use_tool`, under the permissions of the tool that runs. A 64-tool MCP server then adds 0.7 KB to every request instead of 13.6 KB, at the price of a search before the first call of a tool. For one session, `--allowed-tools` offers only the named tools, packs or MCP servers (`--allowed-tools read_file,grep,mcp__github`) and `--disallowed-tools` takes tools away; sub-agents get the same narrowed set. Neither approves anything: that is `--allow`.
- Built-in headless browser, with the `browser` tool pack on (`browser_open`, `browser_snapshot`, `browser_click`, `browser_type`, `browser_act` for scrolling, keys, select lists, hovering, waiting, history, the viewport size and tabs, `browser_screenshot`, `browser_console`, `browser_close`): drives local Chrome or Chromium over CDP on a private pipe (`--remote-debugging-pipe`, so no DevTools TCP port another local process could use) with a fresh `0700` temporary profile, sends every request (WebSockets and workers included) through a loopback egress proxy with the `web_fetch` domain permissions and SSRF/DNS-pinning guards, blocks downloads and `file://`/`chrome://` navigation, keeps pages from opening other applications (a `mailto:` link or script reaches no mail client), returns untrusted accessibility snapshots with the frames of the page in them (clicking and typing work there too, on whatever site a frame is), shows the console and the requests of a page with their headers and bodies, credentials left out, saves `0600` screenshot media artifacts (`/artifacts`), and kills Chrome on exit. The price of the application guard: a page gets no window of its own (what a click wants one for opens in a tab of kode's, up to eight, but a form is not sent to one), a frame cannot navigate the whole page, service workers are bypassed, and a document larger than 8 MiB is refused.
- MCP servers (stdio and Streamable HTTP) from `mcp.servers` in `~/.kode/config.yaml`, or from a project `.mcp.json` / `.kode.yaml` after folder trust and a per-server trust prompt keyed to the exact definition: tools appear as `mcp__<server>__<tool>` with sanitized, size-capped descriptions and schemas frozen at session start; a server's prompts are slash commands, `/mcp__<server>__<prompt> [arguments]`, whose text the model gets marked as the server's words; the tool `mcp__<server>__mcp_resource` lists and reads its resources; a server whose tools or prompts changed is blocked until re-trusted; every call asks per tool (with "don't ask again") unless granted in `permissions.allow_mcp_tools`, also in auto mode; project stdio servers run in the OS sandbox with only their `env_keys`; results are tagged untrusted. `/mcp` lists servers, status, tools and prompts, and trusts, reconnects, enables or disables them.
- Signing in to MCP servers over HTTP (OAuth 2.1 with PKCE): a server without `api_key_env` that wants a sign-in is off until you run `/mcp login <server>`. kode shows the address of the sign-in page and of the server that will get the token, opens the page in your browser after you agree, and takes the answer on a port of `127.0.0.1` that is open only for that long. The tokens are kept in `~/.kode` (mode 0600, out of reach of the sandbox), renewed when they expire, and deleted by `/mcp logout`, by `/mcp untrust` and when the sign-in server no longer accepts them; they do not count for a changed server definition. For a sign-in server that lets no client register itself, register an application with the redirect address `http://127.0.0.1:PORT/callback` and set `oauth: {client_id: ..., callback_port: PORT}` for the server (`"oauth": {"clientId": ..., "callbackPort": PORT}` in `.mcp.json`); a client secret is not supported there.
- Background processes (`bash` with `run_in_background`, `bash_output`, `bash_kill`): run up to 8 long-lived commands in their own process group inside the OS sandbox under the same permission rules (starting one always asks, so `-p` refuses it), let the model wait for the end of one or for a line it prints, inspect or stop them from `/bashes`, and reap the whole group on exit.
- Post-edit hooks in YAML (for example `gofmt -w {file}` on `*.go`), run inside the sandbox.
- Lifecycle hooks on `SessionStart`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `Stop`, `SubagentStop`, `PreCompact` and `Notification`: JSON event payload on stdin, exit `2` to block, no `PreToolUse` hook for a call the rules refuse anyway, its `updated_input` re-evaluated by permissions and shown on the tool line, project hooks gated by folder trust inside the OS sandbox, and project hooks run before your global hooks so your own hooks judge the final input. A `PreToolUse` `ask` always reaches you: tools without their own dialog (`mcp__*`, `browser_*`, `debug_*` included) show a confirmation naming the call, and `-p` refuses the call.
- `kode -p` for scripts: approvals cannot be answered there, so anything that needs one is denied and reported on stderr unless `--allow` or `--permission-mode` permits it. Text piped or redirected into it (up to 256 KiB) is attached to the prompt as untrusted data; a pipe that stays silent for 3 seconds is ignored with a notice, a trailing `-` waits for slow input (`go test ./... | kode -p "why does it fail" -`), and `kode -p -` reads the prompt itself from stdin. `--image shot.png` (repeatable) attaches a picture for a model with `vision: true`. `--append-system-prompt` adds instructions for this session after kode's own (sub-agents do not get them) and `--system-prompt` replaces them (rule files, memory and skills still follow); a repository cannot set either. `--json-schema '{...}'` prints one line of JSON that matches the schema (also `structured_output` in the JSON formats); an answer that does not match goes back once, and the run exits 1 if the second does not match either. `--max-budget-usd` stops the run (and its sub-agents) before the first request after that much was spent; every chat model needs `pricing` for it.
- Structured `-p` output with `--output-format text|json|stream-json`: `json` writes one result object (session ID, token usage, cost, turn count, duration) and `stream-json` writes NDJSON `system/init`, `assistant`, `tool_use`, `tool_result` and `result` events on stdout with notices on stderr; exits `0` on success, `1` on runtime or incomplete-turn errors and `2` on invalid flags.

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/architecture-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/architecture-light.png">
    <img src="assets/readme/architecture-light.png" width="880" alt="Architecture diagram. Inside your machine: Terminal UI (internal/ui) talks to the Agent loop (internal/agent), which calls the LLM client (internal/llm); the LLM client streams over SSE from a model provider outside the machine. The agent uses the Code index (internal/codeindex) and Memory (internal/memory), and sends tool calls through Permissions to Tools (internal/tools). Tools send edits to Language servers (internal/lsp) and bash to the OS sandbox (Seatbelt or Landlock). State lives in ~/.kode. An optional self-hosted server, outside the machine, receives opt-in sync.">
  </picture>
</p>

kode is one flat Go module: `cmd/kode` wires the packages under `internal/` by hand. Only `internal/ui` and `cmd/kode` write to the terminal, only `internal/procgroup` starts processes, and only `internal/config` reads the environment; `golangci-lint` rules and AST tests in `cmd/kode/arch_gate_test.go` enforce these boundaries. [`AGENTS.md`](AGENTS.md) lists the packages and rules.

## Configuration

Start from [`application-config/config.example.yaml`](application-config/config.example.yaml) and [`application-config/example.env`](application-config/example.env), or let `kode init` write them.

| File | Scope | What it may set |
| --- | --- | --- |
| `~/.kode/config.yaml` | you | everything: providers, models and pricing, permissions, hooks, skills, LSP, MCP servers, remote sync, UI, logging |
| `~/.kode/.env` | you | API keys such as `KODE_API_KEY`; a project's own `.env` is never read |
| `.kode.yaml` in a project | the repository | only a model already listed in your `models.choices`, extra ask and deny rules, fewer tool packs (`tools.packs`), skill directories, project hooks (after the folder-trust prompt), and MCP servers (after the folder-trust prompt and a trust prompt per server) |
| `.mcp.json` in a project | the repository | MCP servers, under the same two trust prompts; a server name already in `~/.kode/config.yaml` is ignored |

A cloned repository therefore cannot change your provider, read your API key, widen your allow rules or turn on remote sync.

A provider speaks the OpenAI chat completions API unless `protocol` says otherwise. For Azure OpenAI, add this to `~/.kode/config.yaml` and put the key in `~/.kode/.env` as `KODE_AZURE_API_KEY`:

```yaml
providers:
  azure:
    protocol: azure
    base_url: "https://my-resource.openai.azure.com"
    api_key_env: "KODE_AZURE_API_KEY"
    # api_version: "2024-10-21" # only for the older API; without it kode uses the v1 API
models:
  main:
    provider: azure
    model: my-gpt-deployment # the name of your deployment
    context_window: 128000
```

`protocol: openai-responses` speaks the OpenAI Responses API, where a reasoning model keeps its reasoning from one tool call to the next. Without a `base_url` it goes to `https://api.openai.com/v1`; any other endpoint that has `/responses` and takes the key as a bearer token works by its `base_url`, Azure by `https://my-resource.openai.azure.com/openai/v1`. With `cache_mode: ephemeral_blocks`, for GPT-5.6 and later, sessions share the cached system prompt and tools.

With a ChatGPT plan you need no API key: "ChatGPT plan" in the first setup, `/setup` or `/provider` opens OpenAI's sign-in page in your browser, and requests then count on the limits of the plan. The sign-in is kept in `~/.kode/chatgpt.yaml`, where neither the model nor its commands can read it; `/provider` also signs you out. In `~/.kode/config.yaml` such a provider has `protocol: openai-responses` and `sign_in: chatgpt`. The sign-in needs a browser on the same computer and a direct connection to `auth.openai.com`, not one through an HTTP proxy.

`/provider` adds Google's Gemini API (`protocol: gemini`) and Claude (`protocol: anthropic`) with an API key. Google's models also work on Vertex AI, which signs in with a file instead of a key: that of a service account, or the one `gcloud auth application-default login` writes. Commands that kode runs cannot read `~/.kode` and `~/.config/gcloud`, so keep it there:

```yaml
providers:
  vertex:
    protocol: vertex
    project: my-project
    location: global # or a region such as europe-west1
    credentials_file: "~/.config/gcloud/application_default_credentials.json" # GOOGLE_APPLICATION_CREDENTIALS when left out
```

For Claude, use `protocol: anthropic` with an API key of the Claude Console. Prompt caching is on unless you set `cache_mode: none`, as it is for a provider at openrouter.ai, so `/cost` needs the price of cache writes too:

```yaml
providers:
  anthropic:
    protocol: anthropic
    api_key_env: "KODE_ANTHROPIC_API_KEY"
models:
  main:
    provider: anthropic
    model: claude-opus-5-6
    context_window: 1000000
    vision: true
    pricing: { input_per_1m: 4, cached_per_1m: 0.2, cache_write_per_1m: 5, output_per_1m: 20 }
```

Some models cost more for a long prompt. `long_prompt` has all rates of a request whose prompt is longer than `above_tokens`, for any provider:

```yaml
    pricing: { input_per_1m: 1, output_per_1m: 5, long_prompt: { above_tokens: 100000, input_per_1m: 2, output_per_1m: 10 } }
```

For DeepSeek's own API, choose DeepSeek in `/setup` or `/provider`; kode also recognizes it by its address. It knows the context window and the prices of `deepseek-flash` and `deepseek-v4-pro`, also those of the peak hours (01:00-04:00 and 06:00-10:00 UTC from Monday to Friday, twice the price; kode does not know the Chinese public holidays, which have none), and what you set yourself comes first. `/effort` has the levels `none`, `low`, `high` and `max`, where `none` turns thinking off:

```yaml
providers:
  default:
    protocol: deepseek # implied by base_url: https://api.deepseek.com
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: default
    model: deepseek-flash
    context_window: 1000000
    reasoning_effort: high
```

For Amazon Bedrock, set `protocol: bedrock` and a `region`:

```yaml
providers:
  aws:
    protocol: bedrock
    region: us-east-1
models:
  main:
    provider: aws
    model: us.anthropic.claude-opus-5-6 # a model ID, an inference profile or its ARN
    context_window: 1000000
```

For Claude, Nova and Ergo kode marks what Bedrock may cache. An application inference profile does not say which model it is for: set `cache_mode: none` if it is for another one. The key is a Bedrock API key in `AWS_BEARER_TOKEN_BEDROCK`, or else `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and, for temporary credentials, `AWS_SESSION_TOKEN`, in the environment or `~/.kode/.env`. kode does not read AWS profiles or SSO sessions itself: `eval "$(aws configure export-credentials --format env)"` before you start it.

All of these but the chat completions API were written from the vendors' documentation and tested against local servers, not yet with a real account. If one fails for you, please open an issue.

Environment overrides:

| Variable | Effect |
| --- | --- |
| `KODE_API_KEY`, `KODE_BASE_URL` | key and endpoint of the default provider |
| `KODE_MAIN_MODEL`, `KODE_FAST_MODEL` | model names |
| `KODE_PERMISSION_MODE` | starting mode: `default`, `acceptEdits`, `auto` or `plan` |
| `KODE_NO_FLICKER` | `1` fullscreen, `0` classic renderer |
| `KODE_DISABLE_ALTERNATE_SCREEN` | `1` forces the classic renderer |
| `KODE_PROMPT_SUGGESTIONS` | `false` never suggests your next message, `true` after every turn |
| `KODE_IMAGES` | inline image protocol: `kitty`, `iterm2` or `none` |
| `KODE_HYPERLINKS` | `1` or `0`: OSC 8 links on or off |
| `KODE_HOME` | state directory instead of `~/.kode` |
| `KODE_LOG_LEVEL` | log level of `~/.kode/logs/kode.log` |
| `KODE_REMOTE_MODE`, `KODE_REMOTE_URL`, `KODE_REMOTE_API_KEY` | optional self-hosted sync |

## Security model

- **What runs sandboxed:** every shell command the model runs, every project hook, the debug adapter and project stdio MCP servers, in Seatbelt on macOS or Landlock on Linux. Writes are limited to the worktree, the directories you added with `--add-dir` (commands and post-edit hooks only) and the project tmp dir; network is off unless you approve a command that needs it. If the OS offers no sandbox (for example a Linux kernel without Landlock; `/doctor` reports it), commands not covered by an allow rule still ask, and auto mode falls back to accept edits.
- **What asks:** file edits (outside accept edits, auto and plan), commands not covered by an allow rule, anything matching an ask rule, web and browser domains not yet allowed, MCP tool calls not granted in `permissions.allow_mcp_tools` (auto mode included), debug launches outside auto mode, side-effecting debugger expressions, attaching the debugger to a running process (every time, in every mode: that process is outside the sandbox, what the debugger reads from it goes to the model, and on Linux the debugger itself then runs outside the sandbox too, because Landlock lets nothing trace a process beyond it), any call a `PreToolUse` hook asks about, and in auto mode what the sandbox cannot contain: network use, background processes, deleting whatever `find` or `xargs` finds, and a path outside the workspace that you named in the conversation. A path outside the workspace that only the model thought of is refused in auto mode without a question, and the model is told why. Deny rules always win. When a hook and the tool's own permission both ask about one shell, edit, web, browser, MCP or debugger call, a single dialog names both reasons; "don't ask again" saves only the permission part, never the hook's ask. Launching the headless Chrome itself does not ask, in auto mode too: `browser_open` asks for the domain instead.
- **What does not ask:** your own `!` commands, which run unsandboxed because you typed them.
- **`deny_paths` in shell commands:** `cat`, `head`, `tail`, `less` and `more` are refused a covered file, and any other command that names one asks. A command that reads it without naming it (`grep -r`, `tar`, `git diff`, a script or test run) is not stopped, so keep secrets that matter outside the worktree.
- **API keys exported in your shell** are removed from kode's own environment at startup, so commands kode runs cannot read them back, even on a Mac with SIP disabled. The process of a background session gets them through an inherited descriptor, never in its arguments, its environment block or a file.
- **Background sessions** can only be reached by who knows a key that changes with every start and is kept in `~/.kode/fleet.db` (mode 0600), so a sandboxed command cannot type into one and approve something.
- **What leaves the machine:** model requests (and embedding requests, if configured) to the provider you chose. Provider URLs must be `https`, except `http` on `localhost`.
- **What stays local:** sessions, artifacts, the code index, memory, logs and configuration, all under `~/.kode`.
- **Remote sync is opt-in:** `remote.mode` defaults to `local`, which never contacts a server. Uploading source code for the remote code index asks separately.
- **Untrusted text:** model output, tool output and repository text are escaped before they reach your terminal, so control sequences and bidi characters cannot rewrite the screen.

**Reporting a vulnerability:** please use GitHub's [private vulnerability reporting](https://github.com/OplaTech-Studio/kode/security/advisories/new) for this repository instead of a public issue.

## Performance

Measured on an Apple M4 with `make bench`:

| Benchmark | Result |
| --- | --- |
| Change scan of a 1,000-file repository (`BenchmarkIndexChangeScan`) | about 5.6 ms |
| Change scan of a 5,000-file repository | about 25.8 ms |
| Steady-state prompt cache hit rate over 10 turns (`BenchmarkPromptCacheHitRatio`) | about 86% |
| Raw prompt tokens against a naive agent with the same stable prompt (`BenchmarkPromptCacheAndTokenSavings`) | 77% fewer |

How to read the token numbers:

- Both agents run the same scripted coding workflow with the same stable prompt, so the comparison is raw prompt tokens: what each one sends. kode sends 77% fewer (77.4% on the benchmark fixture) because it truncates noisy tool output, hands searches to a sub-agent and prunes old tool results.
- On a provider without prompt caching every prompt token is billed as input, so that is 77% fewer input tokens billed.
- On a provider with prompt caching, cached tokens are billed at a discount and only uncached tokens at full price. There kode's uncached tokens are about 10% higher than the naive agent's: the prune rewrites history once, and that cache miss is the 10%. With pruning off the uncached totals are level. The saving comes from sending less, not from caching more.
- Output tokens and model quality are not part of these benchmarks.

## Benchmark against other coding agents

**Preliminary: one run per task (two for go-bug), measured on 2026-12-17.** More rounds and a long multi-turn session are still to come, so treat the numbers as an early signal rather than a ranking.

### Setup

- **Same model and provider for every agent:** `deepseek/deepseek-v4-flash-0731` through one [NanoGPT](https://nano-gpt.com) key. Claude Code ran through [CCS (Claude Code Switch)](https://github.com/kaitranntt/ccs), which turns its Anthropic calls into OpenAI-compatible ones; its results show Claude Code's harness on DeepSeek, not Claude Code with Claude models.
- **Token counts come from the provider**, not from the tools: every request went through a local recording proxy that logged the `usage` block of each response.
- **Cost** uses DeepSeek's published V4 Flash peak prices: $0.30 per million uncached input tokens, $0.006 per million cached input tokens, $1.20 per million output tokens.
- **Versions:** kode (this repository), Codex CLI 0.178.0, OpenCode 1.19.6, Qwen Code 0.25.1, Claude Code 2.1.351 via CCS 8.11.1. Each agent ran non-interactively with all permissions granted, in its own temporary home directory, with its default settings otherwise. kode ran in auto mode inside its OS sandbox; the others ran unsandboxed.
- **Tasks** on two real repositories, [gorilla/mux](https://github.com/gorilla/mux) v1.8.1 and [more-itertools](https://github.com/more-itertools/more-itertools) v11.2.1, each squashed to one commit so the fix cannot be found in history. A hidden test or a checklist graded every run after the agent exited.

| Task | What the agent had to do | Graded by |
| --- | --- | --- |
| go-bug | Find and fix query values that were not percent-decoded | Hidden test plus the existing suite |
| go-refactor | Rename three internal functions without touching two similar names | Hidden test plus the existing suite |
| go-explain | Explain how a feature works, without changing code | 6-point checklist, 5 needed |
| py-bug | Fix an off-by-one in `split_at` with `maxsplit` | Hidden test plus the existing suite |
| py-feature | Add `sliding_sum`, exported, with its stub and docs | Hidden test plus the existing suite |
| py-explain | Explain how a feature works, without changing code | 6-point checklist, 5 needed |

### Coding tasks

| | kode | Codex CLI | OpenCode | Qwen Code | Claude Code (via CCS) |
| --- | --- | --- | --- | --- | --- |
| Tasks passed | **7/7** | 7/7 | 5/7 | 7/7 | 7/7 |
| Prompt tokens per solved task | **245k** | 402k | 608k | 460k | 589k |
| Cost per solved task | **$0.014** | $0.021 | $0.022 | $0.035 | $0.045 |
| Uncached input tokens, total | **146k** | 213k | 193k | 600k | 359k |
| Output tokens, total | 40k | 58k | 31k | 43k | 154k |
| Prompt cache hit rate | 91.5% | 92.4% | 93.7% | 81.4% | 91.3% |
| First request (system prompt and tools) | **2.8k** | 8.2k | 7.5k | 15.6k | 12.3k |

Prompt tokens per task:

| Task | kode | Codex CLI | OpenCode | Qwen Code | Claude Code (via CCS) |
| --- | --- | --- | --- | --- | --- |
| go-bug (2 runs) | 468k | 510k | 1,022k (0/2 passed) | 729k | 899k |
| go-explain | **53k** | 594k | 78k | 264k | 301k |
| go-refactor | 213k | **106k** | 409k | 472k | 367k |
| py-bug | **60k** | 153k | 89k | 215k | 115k |
| py-explain | 60k | 114k | **46k** | 160k | 157k |
| py-feature | 396k | 826k | **373k** | 649k | 1,384k |

What the numbers say:

- kode's first request is the smallest by far, so on short tasks it is 3 to 11 times cheaper. Over the whole set it used the fewest prompt tokens and the least money per solved task.
- kode did not win every task: Codex was cheaper on the refactor, and OpenCode was level on the feature task.
- These tasks were short, so no agent reached its pruning or compaction threshold. Long sessions, where kode's compaction costs one cache miss, are not measured yet.
- kode, Codex CLI, OpenCode and Claude Code kept their prompt prefix stable from turn to turn. Qwen Code rewrote earlier messages in most follow-up requests, which is why its cache hit rate is lower.

### Memory across sessions

Session 1 asked each agent to learn and remember five project rules (where files go, a licence header, an error type, a test naming pattern and a changelog prefix). A new session then had to finish a task that depends on them, once in the same checkout and once in a fresh clone of the repository on the same machine. The score is how many rules the second session applied.

| | Session 1 | New session, same checkout | New session, fresh clone | Where the memory came from |
| --- | --- | --- | --- | --- |
| kode, local memory | 14k | 1/5 (177k) | 0/5 (70k) | Local memory graph; the model searched it once |
| kode with a memory-zone server | 27k | **5/5** (151k) | 1/5 (750k) | The server synced 4 facts into the empty clone; the model applied one |
| Codex CLI | 978k | 5/5 (625k) | 5/5 (550k) | Its own session history in the shared home directory |
| Claude Code (via CCS) | 98k | 5/5 (600k) | 5/5 (914k) | The other checkout's auto memory in the shared home directory |
| OpenCode | 26k | 5/5 (234k) | 0/5 (396k) | AGENTS.md, which was not committed |
| Qwen Code | 127k | 5/5 (439k) | 0/5 (867k) | Memory stored per checkout path |

What the numbers say:

- Recall was kode's weak spot in this run. Its facts were stored and synced correctly, including into a fresh clone through the server, but the model had to choose to search memory, and in non-interactive mode it could not pin rules into `MEMORY.md`. Since then kode searches memory by itself on the first message of a session, and `--pin-memory` allows that pin; the table has not been measured again with that.
- kode's first session was the cheapest by a wide margin (14k to 27k tokens against 98k to 978k).
- Codex CLI and Claude Code recovered the rules in the fresh clone because both clones shared one home directory. A second machine with its own home directory is the case a memory server is built for; that run is still to come.

### Caveats

- One run per cell, so single tasks can swing either way.
- CCS asks DeepSeek for high reasoning effort, so most of Claude Code's output tokens are reasoning and its calls are slower. The other agents ran without reasoning, except for the summaries Codex CLI requests.
- The provider's prompt cache is shared per API key, so later runs could reuse prefixes cached by earlier ones.
- kode's sandbox blocked one test that needed to open a network port; the other agents had no sandbox.

## Platform support

| Platform | Status |
| --- | --- |
| macOS, Apple silicon and Intel | ✓ supported, Seatbelt sandbox |
| Linux, arm64 and amd64 | ✓ supported, Landlock sandbox (kernel with Landlock enabled) |
| Windows | ✗ not supported |

## Development

```sh
make check             # fmt, lint (host and GOOS=linux), race tests with architecture gates, govulncheck
make test-integration  # real git, gofmt, zsh and bash, the OS sandbox; gopls and rust-analyzer cases skip if absent
make bench             # change-scan and prompt-token benchmarks
make build             # ./bin/kode, stamped with git describe
```

`make check` is the definition of done for every change. Tests use the standard `testing` package only. Read [`AGENTS.md`](AGENTS.md) before contributing: it holds the package boundaries and the non-negotiable rules.

## License

[MIT](LICENSE)
