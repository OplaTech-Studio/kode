# kode

Minimalist Go CLI Coding Agent (Go 1.27.1+ as pinned in `go.mod`; `modernc.org/sqlite` alone needs 1.26, module `kode`; Tree-sitter needs cgo, a `CGO_ENABLED=0` build falls back to go/ast plus regex outlines). Single binary, zero bloatware, Claude Code-style inline REPL and `/` commands, pure HTTP/SSE OpenAI-compatible LLM layer, strict Prompt Cache invariance, stat + SHA-256 change scan with Tree-sitter AST indexing, and dual-backend Temporal Graph memory.

## Commands

- `make check`: `fmt` + `lint` (host pass plus a `GOOS=linux` pass for `_linux.go` files; includes the `depguard` layer rules) + `test` (`-race`, includes the architecture gates in `cmd/kode/arch_gate_test.go`) + `vuln`. **Definition of done; run before claiming completion of any change.**
- `make test-integration`: integration tests tagged `//go:build integration` (real `git`, `gofmt`, `zsh` process groups, the OS sandbox, cross-process `Flock`). `zsh`, `git` and `gofmt` are required; the `gopls`, `rust-analyzer` and `dlv` cases skip with a reason when the binary is not on `PATH`, and the browser cases when no Chrome or Chromium is installed. CI runs `make check` and this target on macOS and Linux.
- `make bench`: runs the large-repo change-scan benchmark (`BenchmarkIndexChangeScan`: unchanged, all files touched, one file edited) and the prompt-token benchmarks (`BenchmarkPromptCacheHitRatio`, `BenchmarkPromptCacheAndTokenSavings`).
- `make build`: compiles `./bin/kode`, stamping `kode --version` with `git describe --tags --always --dirty`, the short commit and the UTC build time through `-ldflags -X main.version/commit/date` (`cmd/kode/version.go`; without them the module version from `go install` or `dev` is shown).

## Layout & Boundaries (Flat 1-Level Go CLI)

```text
cmd/kode/
  main.go                       CLI flags, `kode init`, signal handling -> runApp(ctx)
  app.go                        hand-wired dependency composition, *os.Root lifecycle
  onboard.go                    first-run onboarding wizard (Claude Code-style) + `/setup`
  version.go                    link-time version stamp with build-info fallback for `kode --version`
  arch_gate_test.go             AST architecture gates (terminal, layout, wall clock, emoji, migration golden sums) + startup gate
internal/
  config/                       zero-spawn .git/worktree repo-id + YAML/env loader + onboarding writer + Secret
  logging/                      lazy zap JSON file logger (~/.kode/logs/kode.log); never writes stdout/stderr
  crash/                        puts the terminal back before a panic in any goroutine ends the process
  httpclient/                   pooled HTTP client + bounded reads + SSE scanner + jittered retry
  procgroup/                    exec.CommandContext with Setsid=true, negative-PGID termination, 10 MiB output cap
  sandbox/                      OS-level sandbox profiles (macOS Seatbelt / Linux Landlock) for shell and hooks
  sqlite/                       lazy modernc.org/sqlite WAL opener + schema migration runner
  pathguard/                    identity-based path checks (worktree, ~/.kode, .git) shared by tools, agent, sandbox
  textutil/                     stdlib-only string helpers shared across packages (UTF-8-safe byte truncation)
  llm/                          OpenAI-compatible HTTP/SSE client, cache modes, dual-model router
    openai/                     llm.Client over OpenAI-compatible HTTP/SSE endpoints
  ui/                           ONLY internal package permitted to write to terminal output
  tools/                        *os.Root workspace tools, multi-agent write locks, native YAML hooks
  agent/                        frozen prefix snapshot, ReAct loop, shell AST permissions, 60%/80% budget
  codeindex/                    worktree-scoped stat + SHA-256 change scan, go-tree-sitter AST outline/chunks, FTS5/RRF + remote sync
  memory/                       hierarchical AGENTS.md, sessions (/resume), MEMORY.md, sqlite graph + remote sync
    remotesync/                 memory outbox push and mirror pull against `kode server`
    sqlitegraph/                local SQLite temporal knowledge graph backend
  artifact/                     /artifacts store (plans, docs, media, line comments, revisions) + artifact_write/read, plan_submit
  browser/                      headless Chrome/Chromium CDP tools over --remote-debugging-pipe (no DevTools TCP port) with isolated 0700 profiles
  lsp/                          opportunistic stdio JSON-RPC client attached post-hook
  dap/                          Debug Adapter Protocol client (Delve over a 0700 unix socket), sandboxed adapter launch, debug_* tools
  mcp/                          MCP client (stdio + Streamable HTTP JSON-RPC), server trust, tool-list digest pinning, mcp__<server>__<tool> tools
  slash/                        built-in / commands (/doctor, /cost, /compact, /setup...) and standalone SKILL.md
```

`llm/openai`, `memory/remotesync` and `memory/sqlitegraph` are the only nested packages; a new one is added to the allowlist in `cmd/kode/arch_gate_test.go` first.

## Non-Negotiable Rules (enforced by `golangci-lint`)

- **Terminal I/O:** Only `cmd/kode` and `internal/ui` may write to terminal output. Elsewhere in `internal/` the standard streams (`os`, `syscall`, `unix`), `os.NewFile`, opening `/dev/tty` or `/dev/std*`, writes to descriptors 0-2, `fmt.Print*`, the `log` and `log/slog` package-level loggers and the `print`/`println` builtins are forbidden, under any import name. Only `internal/ui` and `cmd/kode` may import `golang.org/x/term`; `golang.org/x/sys/unix` is limited to those two and `internal/procgroup`.
- **Environment:** Only `internal/config` may call `os.Getenv` / `os.LookupEnv` / `os.Environ` (or their `syscall` forms). Use `config.Secret` for credentials. YAML decoding uses `KnownFields(true)` (`ErrorUnused`). Secrets never stay in kode's exec-time environment, which other processes can read (`kern.procargs2`, `/proc/<pid>/environ`): `main` first re-executes kode without the variables `ChildEnv` would hide (`config.PlanSecretEnv`, `procgroup.ReexecSelf`) and restores them into the live environment only; nothing may run before that step except the `kode __sandbox` helper.
- **Untrusted repository config:** The `.env` file is read from `~/.kode/.env`, never from the project. A project `.kode.yaml` may only set `models.<role>.model` to a model listed in the user's `models.choices` (other names are ignored with a notice), `permissions.ask_commands`, `permissions.deny_commands`, `permissions.deny_paths`, `skills.dirs` (ask/deny/deny_paths/dirs are appended, so a repository can only narrow) and `hooks` (`post_edit` and the lifecycle events: they run only after the folder-trust prompt, whose digest covers every hook and the content of hook scripts inside the worktree, only inside the OS sandbox, with timeouts capped at 10 minutes, and before the user's global hooks so global policy judges the final input) and `mcp.servers` (as does a project `.mcp.json`: each server needs the folder-trust prompt and its own trust prompt keyed to the exact definition, a name already in `~/.kode/config.yaml` is ignored, and project stdio servers run inside the OS sandbox with only their `env_keys`); project sub-agents in `.kode/agents` need their own trust prompt; providers, API key sources, `lsp`, `remote`, `ui`, log, `default_mode` and `allow_commands` come only from `~/.kode/config.yaml`, so a cloned repository cannot redirect the API key, run commands, or change provider, context window or pricing. Config, `.env` and git pointer files are read only when they are regular files of at most 1 MiB, and a linked worktree joins another repository only when git's back-pointer agrees.
- **Terminal output:** Text from a repository or an upstream server (model names, paths, HTTP error bodies, model and shell output) passes through `ui.TermSafe` before it is printed: control characters and bidi controls (Trojan Source) are shown as escapes.
- **Child Processes:** Only `internal/procgroup` may call `exec.Command*`, build an `exec.Cmd`, or use `os.StartProcess` / `syscall.Exec` / `syscall.ForkExec` (the Landlock helper's final `syscall.Exec` is the one exclusion). Use `internal/httpclient`, never `http.DefaultClient`. Every subprocess runs in a new session (`Setsid: true`, so it leads its own process group and has no controlling terminal) and kills `-pgid` on context cancellation. Detached descendants are reaped after each command (macOS: an in-sandbox reaper; Linux: kode is a child subreaper). `procgroup.Run` keeps at most 10 MiB per output stream.
- **Migrations:** Never edit a released `sqlite.Migration`; add a new version and its SHA-256 to the golden table in `cmd/kode/arch_gate_test.go` (`make check` fails on an edited, removed or unpinned migration). The runner records each migration's SHA-256 and refuses to open `state.db` when an applied one no longer matches, or when it holds a version this binary does not know (written by a newer kode).
- **Path checks:** Every check of where a path lands (inside the worktree, inside `~/.kode`, inside `.git` metadata) goes through `internal/pathguard`, which compares file identity on every ancestor; never compare path strings.
- **Foundation Purity:** Low-level packages (`config`, `logging`, `httpclient`, `procgroup`, `sqlite`, `pathguard`, `crash`, `textutil`) must never import higher-level agent packages (`llm`, `ui`, `tools`, `agent`, `codeindex`, `memory`, `lsp`, `slash`).
- **Startup Latency (< 30ms):** Startup only loads config and captures prefix metadata; opening SQLite, index change scans, loading Tree-sitter grammars, and spawning LSP servers must run lazily or asynchronously after the prompt appears. The startup gate checks that `newApp` opens neither `state.db` nor `kode.log` and times `runApp -p` against a local server and an exec of `kode --version`; its 150 ms budget leaves room for `-race` on a loaded machine.
- **Workspace Sandbox & Write Safety:** All workspace file tools go through `*os.Root`. The project tmp dir is split: `tmp/sandbox` (sandbox read-write, the commands' TMPDIR) and `tmp/logs` (written only by kode with `O_EXCL|O_NOFOLLOW`, read-only to the sandbox). Every `edit_file`/`write_file` enforces 4 layers: per-agent read-before-edit SHA-256 check, unique `old_text`, per-path mutex covering write + post-edit hook (`read_file` and the edit pre-checks read under it, so they never see a formatter's in-place rewrite half done), and atomic temp-file + `root.Rename` under cross-process `syscall.Flock`. Only the debug adapter's sandbox policy sets `AllowLocalDebug` (same-sandbox tracing, loopback sockets, `machdep.virtual_address_size`); shell, background and hook policies never do.
- **Prompt Cache Invariance:** `internal/agent` never reads the wall clock (`time.Now`/`Since`/`Until`). Capture the Frozen Session Prefix Snapshot once at session start (`System` + sorted `ToolSpecs` + sorted auto-skill summaries + root `AGENTS.md` + `MEMORY.md`). Never mutate prefix mid-session; attach lazy `subdir/AGENTS.md` and `skill(name)` contents via `tool_result`. Preserve original `tool_call_id` index order when running read-only tools concurrently.
- **Tests & Anti-Slop:** Stdlib `testing` only (table-driven `t.Run`, hand-written fakes, no `testify`/`mockgen`, no silent `t.Skip`, no external binaries or network in `make test`). Strictly zero emojis or AI-slop comments anywhere in code, UI, prompts, logs, or docs: the gate rejects Extended_Pictographic runes, regional indicators and emoji presentation selectors in Go (escaped literals included), Markdown, JSON, YAML and text files; only the monochrome ✓ ✗ ⏺ are allowed.
