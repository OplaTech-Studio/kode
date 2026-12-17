<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/hero-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="assets/readme/hero-light.png">
    <img src="assets/readme/hero-light.png" width="880" alt="kode: the axolotl pixel mascot, the kode wordmark, the headline '77% fewer prompt tokens. Nothing runs without your say-so.', the go install command, and a kode session that has just fixed a Go retry helper.">
  </picture>
</p>

<h3 align="center">77% fewer prompt tokens. Nothing runs without your say-so.</h3>

<p align="center">
  Edits and commands wait for your <code>y</code>, unless a mode or allow rule you set says otherwise.<br>
  Commands the model runs go through your rules and an OS sandbox. Works with any OpenAI-compatible model.
</p>

<p align="center"><sub>77% is raw prompt tokens against a naive agent with the same stable prompt, measured by <code>make bench</code>: that many fewer input tokens billed on a provider without prompt caching. With caching, uncached tokens come out about 10% higher, because one prune costs a cache miss. <a href="#performance">Details</a>.</sub></p>

<p align="center">
  <a href="https://github.com/SangTran-127/kode/actions/workflows/ci.yml"><img src="https://github.com/SangTran-127/kode/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="https://github.com/SangTran-127/kode/releases/latest"><img src="https://img.shields.io/github/v/release/SangTran-127/kode?sort=semver" alt="Latest release"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/SangTran-127/kode" alt="Go version from go.mod"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/SangTran-127/kode" alt="MIT license"></a>
</p>

## Why kode

- **Sends less.** 77% fewer prompt tokens than a naive agent in `make bench`, with an 86% steady-state cache hit rate over 10 turns. A frozen prompt prefix keeps the provider's cache hitting, old tool output is pruned in batches, and `/compact` summarizes when the window fills.
- **Runs only what you allow.** In the default mode every edit and command waits for your `y`; accept edits, auto and allow rules are switches you flip yourself, and deny rules always win. Commands the model runs go through your deny, ask and allow rules and then an OS sandbox (Seatbelt on macOS, Landlock on Linux): writes stay in the worktree, network stays off unless you approve it.
- **Bring your own model.** Any OpenAI-compatible endpoint over HTTP and SSE: OpenAI, a gateway, or a model on `localhost`.
- **Knows the repository.** A fast change scan, tree-sitter outlines, full-text and optional embedding search, and LSP diagnostics after every edit.
- **Remembers.** Sessions resume, `AGENTS.md` and `MEMORY.md` load into context, and a local temporal memory graph keeps facts across sessions.
- **Installs as one file.** No Node or Python, no daemon; indexing and language servers start after the prompt appears.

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

**Release binaries** for macOS and Linux (arm64 and amd64) are on the [releases page](https://github.com/SangTran-127/kode/releases). Each archive holds the `kode` binary, and `checksums.txt` lists their SHA-256 sums.

```sh
# example: macOS on Apple silicon; replace <version> with a release tag such as v0.1.0
curl -LO https://github.com/SangTran-127/kode/releases/download/<version>/kode_<version>_darwin_arm64.tar.gz
tar -xzf kode_<version>_darwin_arm64.tar.gz
sudo install kode /usr/local/bin/kode
```

**From source** with the Go toolchain named in [`go.mod`](go.mod) and a C compiler (tree-sitter grammars are C, so cgo must be on):

```sh
go install github.com/SangTran-127/kode/cmd/kode@latest
```

A `CGO_ENABLED=0` build still works; code outlines then fall back to `go/ast` plus regular expressions.

## Quick start

```sh
kode init        # pick a provider, model and API key; also runs on first start
cd your-project
kode             # interactive session
kode "why does TestRetry flake?"   # start a session with a first message
kode -p "summarize internal/agent" # answer once and exit
```

`kode init` writes `~/.kode/config.yaml` and keeps the key in `~/.kode/.env`. Inside a session, `/setup` runs the same wizard and `/doctor` checks the provider, the sandbox and the tools. When you quit, kode prints `kode --resume <id>` to pick the session up again.

| Key | Does |
| --- | --- |
| `/` | commands and skills |
| `!` | bash mode: run a shell command yourself |
| `?` | list the shortcuts (on an empty input) |
| `shift+tab` | cycle mode: default, accept edits, auto, plan |
| `enter` / `shift+enter` | send / new line (`\` then `enter` works in any terminal, tmux included) |
| `up` / `down` | move in the command menu, or browse input history |
| `ctrl+r` | search earlier prompts in this project |
| `ctrl+v` | paste an image from the clipboard |
| `esc` | close the command menu, or leave bash mode |
| `ctrl+c` | clear the input, or stop the running turn |
| `wheel`, `pgup` / `pgdn` | scroll the conversation (fullscreen) |
| `ctrl+home` / `ctrl+end` | jump to the top or the bottom (fullscreen) |
| `ctrl+l` | redraw the screen |
| `ctrl+z` | suspend; `fg` brings the session back |

Built-in commands: `/help`, `/clear`, `/compact`, `/model`, `/cost`, `/doctor`, `/permissions`, `/memory`, `/resume`, `/lsp`, `/tui`, `/mascot`, `/setup`, `/quit`.

## Features

### Terminal UI

- Fullscreen renderer by default: alternate screen, input pinned at the bottom, wheel and PgUp scrolling, a "Jump to bottom" or "N new messages" pill while you read back, drag to select and copy.
- Classic inline renderer that uses your terminal's own scrollback: `/tui classic`, or `KODE_NO_FLICKER=0` for one run.
- Streaming markdown: headings, lists, tables, fenced code with highlighting, diffs.
- Inline images in kitty-protocol terminals and iTerm2, and OSC 8 hyperlinks where the terminal supports them.

### Safety: sandbox and permissions

- Four modes on `shift+tab`, or `--permission-mode` and `permissions.default_mode`:

  | Mode | File edits | Commands the model runs |
  | --- | --- | --- |
  | default | ask | ask |
  | accept edits | run | ask |
  | auto | run | run inside the OS sandbox; ask for network, risky options and anything the sandbox cannot contain |
  | plan | no edits | ask |

- `deny_commands`, `ask_commands` and `allow_commands` rules match command prefixes after the shell command is parsed. `--allow "go test"` adds a rule for one run.
- Model-run shell commands and post-edit hooks run in Seatbelt (macOS) or Landlock (Linux): writes only inside the worktree and a project tmp dir, no network unless you approve it, and credential stores and shell histories under your home directory unreadable.
- `!` bash mode is for you: the command runs unsandboxed as you, and its output joins your next message.

### Context and caching

- ReAct loop over a frozen prompt prefix (system prompt, sorted tools, skills summary, root `AGENTS.md`, `MEMORY.md`) captured once per session, so every turn can hit the provider's prompt cache.
- Old tool output is pruned in batches at budget thresholds rather than every turn, so a prune costs one cache miss.
- `/compact` summarizes the conversation with the compact model when the window fills; `/cost` shows tokens and cost so far.
- Sub-agents: `explore_codebase` searches in a read-only sub-agent with its own context; `task` delegates work and can run in its own git worktree.
- A main model and a fast model, with `/model` to switch between the choices you list in config.

### Code intelligence

- Worktree change scan: `stat` first, SHA-256 only for files whose metadata changed.
- Tree-sitter outlines and chunks for Go, Rust, Python, JavaScript, TypeScript and Bash.
- Search with SQLite FTS5 (BM25) and optional embeddings, fused with reciprocal rank fusion.
- Language servers after each edit: `gopls` starts automatically; `vtsls` or `typescript-language-server`, `pyright-langserver` and `rust-analyzer` start after you trust the project.

### Memory

- Sessions are saved per project: `/resume` picks one, `kode --resume <id>` or `kode --resume` (latest) reopens it.
- `AGENTS.md` at the root is part of the prefix; nested `AGENTS.md` files are attached when the agent works in that directory, without touching the prefix. `/memory` shows, adds to or clears the notes pinned in `MEMORY.md`.
- A local temporal memory graph in SQLite keeps the facts the agent records; a fact is superseded or invalidated, not silently overwritten.
- Optional sync with a self-hosted server (`remote.mode: sync`). Local state stays the source of truth, so kode keeps working offline.

### Extensibility

- Markdown skills: a `SKILL.md` in `~/.kode/skills/`, `.kode/skills/` or a configured directory becomes `/<name>`.
- Post-edit hooks in YAML (for example `gofmt -w {file}` on `*.go`), run inside the sandbox.
- `kode -p` for scripts: approvals cannot be answered there, so anything that needs one is denied and reported on stderr unless `--allow` or `--permission-mode` permits it.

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
| `~/.kode/config.yaml` | you | everything: providers, models and pricing, permissions, hooks, skills, LSP, remote sync, UI, logging |
| `~/.kode/.env` | you | API keys such as `KODE_API_KEY`; a project's own `.env` is never read |
| `.kode.yaml` in a project | the repository | only a model already listed in your `models.choices`, extra ask and deny rules, skill directories, and post-edit hooks (after the folder-trust prompt) |

A cloned repository therefore cannot change your provider, read your API key, widen your allow rules or turn on remote sync.

Environment overrides:

| Variable | Effect |
| --- | --- |
| `KODE_API_KEY`, `KODE_BASE_URL` | key and endpoint of the default provider |
| `KODE_MAIN_MODEL`, `KODE_FAST_MODEL` | model names |
| `KODE_PERMISSION_MODE` | starting mode: `default`, `acceptEdits`, `auto` or `plan` |
| `KODE_NO_FLICKER` | `1` fullscreen, `0` classic renderer |
| `KODE_DISABLE_ALTERNATE_SCREEN` | `1` forces the classic renderer |
| `KODE_IMAGES` | inline image protocol: `kitty`, `iterm2` or `none` |
| `KODE_HYPERLINKS` | `1` or `0`: OSC 8 links on or off |
| `KODE_HOME` | state directory instead of `~/.kode` |
| `KODE_LOG_LEVEL` | log level of `~/.kode/logs/kode.log` |
| `KODE_REMOTE_MODE`, `KODE_REMOTE_URL`, `KODE_REMOTE_API_KEY` | optional self-hosted sync |

## Security model

- **What runs sandboxed:** every shell command the model runs and every project post-edit hook, in Seatbelt on macOS or Landlock on Linux. Writes are limited to the worktree and the project tmp dir; network is off unless you approve a command that needs it. If the OS offers no sandbox (for example a Linux kernel without Landlock; `/doctor` reports it), commands not covered by an allow rule still ask, and auto mode falls back to accept edits.
- **What asks:** file edits (outside accept edits, auto and plan), commands not covered by an allow rule, anything matching an ask rule, and in auto mode anything the sandbox cannot contain. Deny rules always win.
- **What does not ask:** your own `!` commands, which run unsandboxed because you typed them.
- **What leaves the machine:** model requests (and embedding requests, if configured) to the provider you chose. Provider URLs must be `https`, except `http` on `localhost`.
- **What stays local:** sessions, the code index, memory, logs and configuration, all under `~/.kode`.
- **Remote sync is opt-in:** `remote.mode` defaults to `local`, which never contacts a server. Uploading source code for the remote code index asks separately.
- **Untrusted text:** model output, tool output and repository text are escaped before they reach your terminal, so control sequences and bidi characters cannot rewrite the screen.

**Reporting a vulnerability:** please use GitHub's [private vulnerability reporting](https://github.com/SangTran-127/kode/security/advisories/new) for this repository instead of a public issue.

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

## Platform support

| Platform | Status |
| --- | --- |
| macOS, Apple silicon and Intel | ✓ supported, Seatbelt sandbox |
| Linux, arm64 and amd64 | ✓ supported, Landlock sandbox (kernel with Landlock enabled) |
| Windows | ✗ not supported |

## Development

```sh
make check             # fmt, lint (host and GOOS=linux), race tests with architecture gates, govulncheck
make test-integration  # real git, gofmt, zsh, the OS sandbox; gopls and rust-analyzer cases skip if absent
make bench             # change-scan and prompt-token benchmarks
make build             # ./bin/kode, stamped with git describe
```

`make check` is the definition of done for every change. Tests use the standard `testing` package only. Read [`AGENTS.md`](AGENTS.md) before contributing: it holds the package boundaries and the non-negotiable rules.

## License

[MIT](LICENSE)
