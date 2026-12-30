package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultShellTimeout  = 120 * time.Second
	maxShellTimeout      = 10 * time.Minute
	maxBackgroundTimeout = 24 * time.Hour
)

type shellArgs struct {
	Command         string `json:"command"`
	TimeoutMs       int    `json:"timeout_ms,omitempty"`
	RunInBackground bool   `json:"run_in_background,omitempty"`
	Network         bool   `json:"network,omitempty"`
}

type shellTool struct {
	state *sharedFSState
}

func newShellTool(st *sharedFSState) Tool {
	return &shellTool{state: st}
}

func (t *shellTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "bash",
		Description: "Run a shell command inside the workspace, in an OS sandbox. Temporary files go to $TMPDIR, not /tmp.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": {
      "type": "string",
      "description": "Shell command to execute in the workspace root."
    },
    "timeout_ms": {
      "type": "integer",
      "description": "Optional timeout in milliseconds (foreground default: 120000, max: 600000; background runs until exit or bash_kill when omitted)."
    },
    "run_in_background": {
      "type": "boolean",
      "description": "Start it in the background and return its process id, such as 'bg_1', at once; read it with bash_output, stop it with bash_kill."
    },
    "network": {
      "type": "boolean",
      "description": "Ask for network access, also to serve on a port; without it only known commands such as curl or npm install get it."
    }
  },
  "required": ["command"]
}`),
	}
}

// backgroundReason is the approval reason for run_in_background, worded as
// the shell policy words "cmd &".
const backgroundReason = "starts a background process"

func (t *shellTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a shellArgs
	_ = json.Unmarshal(raw, &a)
	return RiskExecShell, "bash: " + commandLabel(a.Command)
}

// What a command begins with before it does anything, and paths too long to read.
var (
	goesThere = regexp.MustCompile(`^cd\s+(?:"[^"]*"|'[^']*'|[^\s;&|]+)\s*(?:&&|;|\n)\s*`)
	setsVars  = regexp.MustCompile(`^(?:export\s+)?(?:[A-Za-z_]\w*=(?:"[^"]*"|'[^']*'|[^\s;&|"'()]*)\s+)*[A-Za-z_]\w*=(?:"[^"]*"|'[^']*'|[^\s;&|"'()]*)\s*(?:&&|;|\n)\s*`)
	longPath  = regexp.MustCompile(`(^|[\s"'=(])(?:/[\w.@+-]+){2,}(/[\w.@+-]+/[\w.@+-]+)`)
)

const maxCommandLabel = 160

// commandLabel is a command in one line that says what it does: without the way
// to its directory, and with the ends of long paths.
func commandLabel(command string) string {
	cmd := strings.TrimSpace(command)
	for {
		rest := setsVars.ReplaceAllString(goesThere.ReplaceAllString(cmd, ""), "")
		if rest == cmd || rest == "" {
			break
		}
		cmd = rest
	}
	cmd = longPath.ReplaceAllString(cmd, "$1…$2")
	if idx := strings.IndexByte(cmd, '\n'); idx >= 0 {
		cmd = cmd[:idx] + " ..."
	}
	if len(cmd) > maxCommandLabel {
		cmd = textutil.TruncateUTF8(cmd, maxCommandLabel) + "..."
	}
	return cmd
}

// shellCall is a bash call the rules do not refuse. Its plan may still ask.
type shellCall struct {
	args        shellArgs
	ac          AgentContext
	plan        agent.ShellPlan
	asksNetwork bool // the model says so, and the command does not show it
	movedTmp    bool // see tmpInside
	approved    bool // nothing keeps it from running any more
}

func (t *shellTool) check(ctx context.Context, raw json.RawMessage) (call shellCall, denied *CallOutput) {
	if call.args, denied = decodeStrictToolArgs[shellArgs](raw, "bash"); denied != nil {
		return call, denied
	}
	call.args.Command = strings.TrimSpace(call.args.Command)
	call.ac = AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker)
	switch {
	case call.args.TimeoutMs < 0:
		return call, &CallOutput{Content: "bash: timeout_ms must not be negative", Summary: "invalid timeout", IsError: true}
	case call.args.Command == "":
		return call, &CallOutput{Content: "bash: command is required", IsError: true}
	case call.ac.Authorizer == nil:
		return call, &CallOutput{Content: "bash: permission authorizer is not configured", IsError: true}
	case call.args.RunInBackground && call.ac.Authorizer.Mode() == agent.ModePlan:
		return call, &CallOutput{Content: "background processes are blocked in plan/read-only mode", Summary: "denied", IsError: true}
	}
	call.plan = call.ac.Authorizer.EvaluateShell(call.args.Command)
	if moved, made, words := tmpInside(call.args.Command, t.state.ws.SandboxTmpDir); moved != call.args.Command && call.ac.Authorizer.SandboxAvailable() {
		plan := call.ac.Authorizer.EvaluateShell(moved)
		if plan.Decision == agent.DecisionAllow && (made || call.plan.Decision != agent.DecisionAllow) ||
			plan.Decision == agent.DecisionAsk && (call.plan.Decision == agent.DecisionDeny || call.plan.Decision == agent.DecisionAsk && words) {
			call.args.Command, call.plan, call.movedTmp = moved, plan, true
		}
	}
	if call.plan.Decision == agent.DecisionDeny {
		return call, &CallOutput{Content: "command denied by policy: " + call.plan.Reason, Summary: "denied", IsError: true}
	}
	if call.args.Network && !call.plan.NeedsNetwork {
		call.asksNetwork, call.plan = true, call.ac.Authorizer.WithNetwork(call.plan)
		if call.plan.Decision == agent.DecisionDeny {
			return call, &CallOutput{Content: "network access denied: " + call.plan.Reason, Summary: "denied", IsError: true}
		}
	}
	return call, nil
}

var (
	tmpPath   = regexp.MustCompile(`(^|[\s"'=(:<>,;&])(?:/private|/var)?/tmp/([\w.@+-]+)`)
	plainPath = regexp.MustCompile(`^[\w./@+-]+$`)
)

// tmpInside is command with the temporary directory dir of the project in place of
// /tmp, which models write to by habit. A command that names something that is in /tmp
// already means that, and stays as it is, and so does what is only text. made reports that an earlier command has
// left something there under one of the names.
// words is that each place begins a word, and is not inside of code or data in quotes.
func tmpInside(command, dir string) (moved string, made, words bool) {
	if !plainPath.MatchString(dir) {
		return command, false, false
	}
	words = true
	text := agent.TextSpans(command, func(file string) bool { return tmpPath.MatchString(file) })
	done := 0
	var b strings.Builder
	for _, m := range tmpPath.FindAllStringSubmatchIndex(command, -1) {
		if slices.ContainsFunc(text, func(s [2]int) bool { return s[0] <= m[4] && m[4] < s[1] }) {
			continue
		}
		name := command[m[4]:m[5]]
		if _, err := os.Lstat(filepath.Join("/tmp", name)); err == nil {
			return command, false, false
		}
		_, err := os.Lstat(filepath.Join(dir, name))
		made = made || err == nil
		words = words && strings.Trim(command[m[2]:m[3]], " \t\n<>") == ""
		b.WriteString(command[done:m[3]] + dir + "/" + name)
		done = m[5]
	}
	return b.String() + command[done:], made, words
}

// Deny implements Denier.
func (t *shellTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, denied := t.check(ctx, raw)
	return denied
}

func (t *shellTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	call, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	out, err := t.run(ctx, &call)
	if call.movedTmp && call.approved && err == nil {
		out.Content += "\n[/tmp is closed to your commands. This one ran with " + t.state.ws.SandboxTmpDir + " in its place, which is $TMPDIR: use that.]"
	}
	return out, err
}

func (t *shellTool) run(ctx context.Context, call *shellCall) (CallOutput, error) {
	args, ac, plan := call.args, call.ac, call.plan
	cmdStr := args.Command
	if args.RunInBackground && t.state.bg.AtCapacity() {
		return backgroundCapacityError(), nil
	}

	hidden, unlisted, err := t.hideDenied(ctx, ac, cmdStr, &plan)
	if err != nil {
		return CallOutput{}, err
	}
	useDirectArgv := plan.Decision == agent.DecisionAllow && len(plan.DirectArgv) > 0
	// forcedAsk marks an ask the policy alone would allow; the dialog must not
	// approve it by re-checking the policy.
	// A PreToolUse "ask" shares the policy's dialog, which names both reasons.
	forcedAsk := call.asksNetwork || unlisted
	if askReason := hookForceAskFromContext(ctx); askReason != "" && plan.Decision != agent.DecisionDeny {
		if plan.Decision == agent.DecisionAllow {
			plan.Decision, plan.Reason = agent.DecisionAsk, ""
		}
		plan.Reason = HookAskReason(askReason, plan.Reason)
		useDirectArgv = false
		forcedAsk = true
	}
	// A background process outlives the turn, so a person is asked. In auto mode
	// it is enough that it stays in the sandbox and ends with the session.
	if args.RunInBackground && plan.Decision == agent.DecisionAllow && ac.Authorizer.Mode() != agent.ModeAuto {
		plan.Decision = agent.DecisionAsk
		plan.Reason = backgroundReason
		useDirectArgv = false
		forcedAsk = true
	}

	// Never run outside the OS sandbox without a person saying yes, whatever the
	// authorizer decided.
	if !t.state.sandboxStatus.Available {
		plan.Decision = agent.DecisionAsk
		const note = "OS sandbox unavailable: the command would run unsandboxed"
		if !strings.Contains(plan.Reason, "sandbox") {
			plan.Reason = strings.TrimPrefix(plan.Reason+"; "+note, "; ")
		}
	}

	folder := ""
	if plan.Decision == agent.DecisionAsk {
		opened, denied, err := t.approveShellCommand(ctx, ac, cmdStr, plan, args.RunInBackground, forcedAsk)
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
		folder = opened
	}

	call.approved = true
	env := childEnv(t.state.cfg, t.state.ws)
	if folder != "" {
		env = append(env, "PATH=/usr/bin:/bin") // the cp of the system, and none that lies in the workspace
	}
	var spec procgroup.Spec
	if useDirectArgv {
		spec = procgroup.Spec{
			Path: plan.DirectArgv[0],
			Args: plan.DirectArgv[1:],
			Dir:  t.state.ws.WorktreeRoot,
			Env:  env,
		}
	} else {
		spec = procgroup.DefaultShell().Spec(cmdStr, t.state.ws.WorktreeRoot, env)
	}

	policy := t.commandPolicy(cmdStr, plan.NeedsNetwork, args.RunInBackground, hidden)
	if policy != nil && folder != "" {
		policy.ExtraWritePaths = append(policy.ExtraWritePaths, folder)
	}
	closedRoot := policy != nil && t.state.sandboxStatus.Gap != nil && t.state.sandboxStatus.Gap(ctx) != ""
	if closedRoot {
		t.state.makeInRoot(cmdStr)
	}

	if args.RunInBackground {
		return t.startBackground(ctx, args, spec, policy)
	}

	timeout := defaultShellTimeout
	if args.TimeoutMs > 0 {
		timeout = atMost(args.TimeoutMs, time.Millisecond, maxShellTimeout)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec.KeepEnds = true
	before := t.state.shownFiles(cmdStr)
	rewritten := t.state.rewritten(ac, cmdStr)
	out := executeShellSpec(runCtx, timeout, t.state.runner, spec, policy)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return CallOutput{}, ctxErr
	}
	out = t.state.explainHidden(explainOffline(explainBlind(explainSignIn(t.explainClosed(ctx, out, cmdStr, policy, env, closedRoot), cmdStr, policy), cmdStr, policy), policy), hidden)
	rules, shown := t.state.countAsRead(ctx, ac, out.Content, before)
	out.Rules, out.Text = rules, shown > len(out.Content)/2
	out.Content = shorter(cmdStr, out.Content)
	if agent.LeavesRunning(cmdStr) {
		out.Content += endedWithItNote
	}
	rewritten()
	return out, nil
}

// endedWithItNote is for a command that starts something with &. Without it a model
// started a web server that way, and then looked in the browser for what was wrong.
const endedWithItNote = "\n[what this command started with & has ended with it; run_in_background keeps a server running]"

// viewsProcesses matches a command that looks at what runs on the machine.
var viewsProcesses = regexp.MustCompile(`(?:^|[\s;|&(/])(?:ps|top|lsof|pgrep)(?:\s|$|[;|&)])`)

// atMost is n units, or most when that is less; a huge n must not overflow.
func atMost(n int, unit, most time.Duration) time.Duration {
	return time.Duration(min(n, int(most/unit))) * unit
}

// inPlace matches a command that writes into files it names: sed -i, perl -0pi,
// gofmt -w, a script with open(...).write, a redirection, cp.
var inPlace = regexp.MustCompile(`\s-\w*[iw]\b|\s--(?:write|fix|in-place)\b|\bwrite|[^0-9&]>|(?:^|[\s;|&(])(?:tee|cp|mv|patch|git (?:checkout|restore))\s`)

// rewritten returns what to call after command has run: the files that the agent
// knew and that its own command names and changes are still known to it, so it need
// not read them again, or send a whole file twice. A file that somebody else has
// changed before is not known, and stays so.
//
// The change has to come within ownChange of the start: the user may save the file
// while the tests behind a gofmt run, and that is news to the agent.
func (s *sharedFSState) rewritten(ac AgentContext, command string) func() {
	const ownChange = 3 * time.Second
	started := time.Now()
	var known []changeTarget
	digest := func(f changeTarget) (sum [sha256.Size]byte, ok bool) {
		data, _, exists, bad := s.readUnderPathLock(f.relPath, f.trackerKey)
		return sha256Bytes(data), exists && bad == nil
	}
	if inPlace.MatchString(command) {
		for key := range ac.ReadTracker.Snapshot() {
			if !strings.Contains(command, filepath.Base(key)) {
				continue
			}
			rel, key, denied := s.resolveWritableRelPath(key)
			f := changeTarget{relPath: rel, trackerKey: key}
			if denied != nil {
				continue
			}
			if sum, ok := digest(f); ok && ac.ReadTracker.Matches(key, sum) {
				known = append(known, f)
			}
		}
	}
	return func() {
		for _, f := range known {
			info, err := os.Stat(f.trackerKey)
			if sum, ok := digest(f); ok && err == nil && info.ModTime().Sub(started) < ownChange {
				ac.ReadTracker.Record(f.trackerKey, sum)
			}
		}
	}
}

// place is what grep, nl and cat -n put before a line.
var place = regexp.MustCompile(`^(?:[^\s:]+:)?\s*\d+[:\t-]`)

// showsOf returns which of texts output shows something of: one of its lines is a line of
// that text and of no other. size is how much of output are lines of any of them.
func showsOf(output string, texts map[changeTarget][]byte) (shown map[changeTarget]bool, size int) {
	const most = 5000 // of a loop over several files
	owners := map[string][]changeTarget{}
	for f, text := range texts {
		for l := range bytes.Lines(text) {
			l := string(bytes.TrimSpace(l))
			if len(l) > 2 && !slices.Contains(owners[l], f) {
				owners[l] = append(owners[l], f)
			}
		}
	}
	shown = map[changeTarget]bool{}
	n := 0
	for line := range strings.Lines(output) {
		owned := false
		for _, l := range []string{line, place.ReplaceAllString(line, "")} {
			of := owners[strings.TrimSpace(l)]
			if len(of) == 1 {
				shown[of[0]] = true
			}
			owned = owned || len(of) > 0
		}
		if owned {
			size += len(line)
		}
		if n++; n == most {
			break
		}
	}
	return shown, size
}

// maxMatching is how many files the patterns of one command may stand for.
const maxMatching = 200

// matching puts the files in place of the names that are patterns.
func (s *sharedFSState) matching(names []string) []string {
	var files []string
	for _, name := range names {
		pattern := strings.TrimPrefix(name, s.ws.WorktreeRoot+"/")
		if _, err := s.wsRoot.Lstat(pattern); err == nil || !strings.ContainsAny(name, "*?[") {
			files = append(files, name) // app/[id]/page.tsx is a name too
			continue
		}
		found, _ := fs.Glob(s.wsRoot.FS(), pattern) // none for the pattern of a grep and what is elsewhere
		files = append(files, found[:min(len(found), maxMatching)]...)
	}
	return files
}

// shownFiles digests the workspace files whose text a command prints.
func (s *sharedFSState) shownFiles(command string) map[changeTarget][sha256.Size]byte {
	sums := map[changeTarget][sha256.Size]byte{}
	for _, name := range s.matching(agent.ShownFiles(command)) {
		rel, key, denied := s.resolveWritableRelPath(name)
		if denied != nil {
			continue
		}
		if data, _, exists, bad := s.readUnderPathLock(rel, key); exists && bad == nil {
			sums[changeTarget{relPath: rel, trackerKey: key}] = sha256Bytes(data)
		}
	}
	return sums
}

// countAsRead takes the files of which output shows something for read, so the
// agent may edit them without a read_file of what it has just seen. As with
// read_file, a part of a file is enough. A file that changed while the command ran
// is left out: what was shown may be the old text. It returns the rules of the
// directories that the agent has come to, and how many bytes of output are lines of files.
func (s *sharedFSState) countAsRead(ctx context.Context, ac AgentContext, output string, before map[changeTarget][sha256.Size]byte) (rules string, shown int) {
	if len(before) == 0 {
		return "", 0
	}
	texts := map[changeTarget][]byte{}
	for f := range before {
		texts[f], _, _, _ = s.readUnderPathLock(f.relPath, f.trackerKey)
	}
	var beside strings.Builder
	files, shown := showsOf(output, texts)
	for f := range files {
		if sum := sha256Bytes(texts[f]); before[f] == sum && s.hiddenFrom(ac, f.relPath) == "" {
			ac.ReadTracker.Record(f.trackerKey, sum)
			beside.WriteString(s.besideFile(ctx, filepath.Dir(f.relPath), f.relPath))
		}
	}
	return beside.String(), shown
}

func (t *shellTool) startBackground(ctx context.Context, args shellArgs, spec procgroup.Spec, policy *sandbox.Policy) (CallOutput, error) {
	var bgTimeout time.Duration
	if args.TimeoutMs > 0 {
		bgTimeout = atMost(args.TimeoutMs, time.Millisecond, maxBackgroundTimeout)
	}
	id, err := t.state.bg.Start(ctx, args.Command, spec, policy, bgTimeout)
	if errors.Is(err, errBackgroundLimitReached) {
		return backgroundCapacityError(), nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CallOutput{}, ctxErr
		}
		return CallOutput{
			Content: "start background command failed: " + ui.ClipOneLine(err.Error(), 240),
			Summary: "exec error",
			IsError: true,
		}, nil
	}
	return CallOutput{
		Content: fmt.Sprintf(
			"started background process %s\ncommand: %s\nuse bash_output with id %q to read output and bash_kill to stop it%s",
			id,
			ui.ClipOneLine(args.Command, 200),
			id,
			t.state.newsOfEnd(),
		),
		Summary: "started " + id,
	}, nil
}

// offlineFailure matches what programs print when they cannot reach the
// network, or open a port for a test. A pipe hides the exit code, so only the
// text can tell.
var offlineFailure = regexp.MustCompile(`(?i)could not resolve host|name resolution|nodename nor servname|ENOTFOUND|EAI_AGAIN|dns error|no such host|network is unreachable|failed to lookup address|(?:127\.0\.0\.1|localhost|\[::1\])\S*[^\n]*connection refused|command timed out after|\b(?:bind|listen|connect|socket)\b(?:[^\n]*\n){0,2}[^\n]*(?:operation not permitted|permission denied|\bEPERM\b|\bEACCES\b)`)

// offlineTail reaches over the stack trace that Go prints below such an error.
const offlineTail = 4000

// offlineCheckTail reaches over the results of the other packages, which a check of
// all tests prints after the one that failed.
const offlineCheckTail = 256 << 10

const offlineNote = "[This command had no network access, which a server on this machine needs too. If it needs that, run it again with \"network\": true, also when nobody is there: auto mode decides about it by itself.]"

// explainOffline tells the model of the sandbox what it would otherwise try
// again and again.
func explainOffline(out CallOutput, policy *sandbox.Policy) CallOutput {
	if policy != nil && !policy.AllowNetwork && !strings.HasSuffix(out.Content, offlineNote) && offlineFailure.MatchString(textutil.TailUTF8(out.Content, offlineTail)) {
		out.Content += "\n" + offlineNote
	}
	return out
}

// signInCommand matches commands that use a sign-in of the user, which the
// sandbox hides (DefaultPolicy), and signInFailure what they print without one:
// the exit code is that of the last command, such as the tail in "git push 2>&1
// | tail". They only choose when to add signInNote.
var (
	signInCommand = regexp.MustCompile(`\b(gh|glab|ssh|scp|sftp)\s|\bgit\b(?:[^|;&\n]|\\\n)*\s(push|pull|fetch|clone|ls-remote|(?:remote|submodule)\b[^|;&\n]*\supdate)\b`)
	signInFailure = regexp.MustCompile(`(?i)permission denied \(|host key verification failed|could not read (?:username|password)|authentication failed|\b(?:gh|glab) auth login\b`)
)

const moduleHomeNote = "[Your commands cannot write to the user's cache of downloaded modules. This project has a cache of its own from now on: " +
	"run the command again, with \"network\": true.]"

const signInNote = "[Your commands cannot read the user's SSH keys and GitHub or git sign-ins. If the command failed for that, " +
	"do not try again: ask the user to send it as a command of their own, on a line that starts with \"!\".]"

// nestedSandbox matches what macOS prints for a program that starts a sandbox of
// its own, which it cannot do inside another.
var nestedSandbox = regexp.MustCompile(`sandbox_apply: Operation not permitted`)

const nestedSandboxNote = "[Your commands run in a sandbox already, so this program cannot start its own: " +
	"swift build, run and test take --disable-sandbox.]"

// noTerminal matches what programs print that find no pseudo-terminal: the sandbox has none.
var noTerminal = regexp.MustCompile(`(?i)out of pty devices|no more ptys|(?:failed to|cannot|can't|could not) (?:create|allocate|open) (?:a )?pseudo-?terminal|\b(?:openpty|forkpty|posix_openpt)\b.{0,40}(?:denied|not permitted|failed|error)|/dev/ptmx.{0,40}(?:denied|not permitted)|(?:denied|not permitted).{0,40}/dev/ptmx`)

const noTerminalNote = "[Your commands have no pseudo-terminal, so a program that draws in one, such as an editor or a notebook, cannot be seen from here, " +
	"with script, expect, pty or tmux either: look for no way to get one. But start the very command that you will give to the user, every word of it, with < /dev/null and a time limit: " +
	"a wrong word or a missing file is told before a screen is needed. Check the rest, such as the files and the kernel, without the program. " +
	"Then tell the user that command, and that you have not seen it open.]"

// notAllowed is what a command prints that may not create a file. On some Linux
// systems none may in the root of the project, see sandbox.Status.Gap.
var notAllowed = regexp.MustCompile(`(?i)permission denied|\bEACCES\b`)

// explainClosed tells what to do about the places that the sandbox closes to a
// tool: nothing that the tool prints says that.
func (t *shellTool) explainClosed(ctx context.Context, out CallOutput, command string, policy *sandbox.Policy, env []string, closedRoot bool) CallOutput {
	switch {
	case policy == nil:
	case nestedSandbox.MatchString(out.Content):
		out.Content += "\n" + nestedSandboxNote
	case noTerminal.MatchString(out.Content):
		out.Content += "\n" + noTerminalNote
	case sandbox.GiveModuleHome(out.Content, policy.ProjectTmpDir, env):
		out.Content += "\n" + moduleHomeNote
	case gitRefused.MatchString(out.Content):
		out.Content += "\n" + t.state.explainGit(ctx, command, out.Content)
	case out.IsError && officeCommand.MatchString(command) && !officeSaidWhy.MatchString(out.Content):
		out.Content += "\n" + officeNote(runtime.GOOS)
	case t.state.refusedOutside(out.Content, policy):
		out.Content += "\n" + closedOutsideNote
		out.Printed += "\n" + closedOutsideShown
	case closedRoot && (out.IsError && notAllowed.MatchString(out.Content) || refusedInRoot(out.Content, policy.WorktreeRoot) || firstTime(ctx, closedRootKey)):
		out.Content += "\n" + closedRootNote
	}
	return out
}

// commandPolicy is what the sandbox lets a command do, nil where there is none.
func (t *shellTool) commandPolicy(command string, network, background bool, hidden []string) *sandbox.Policy {
	if !t.state.sandboxStatus.Available {
		return nil
	}
	policy := t.state.sandboxPolicy(network)
	policy.SeeProcesses = !network && viewsProcesses.MatchString(command)
	// Nobody could reach a server that goes on in a network of its own.
	policy.PrivateLoopback = !network && !background
	policy.DenyReadPaths = append(policy.DenyReadPaths, hidden...)
	return policy
}

func explainSignIn(out CallOutput, command string, policy *sandbox.Policy) CallOutput {
	if policy != nil && signInCommand.MatchString(command) && (out.IsError || signInFailure.MatchString(out.Content)) {
		out.Content += "\n" + signInNote
		out.Printed += "\n" + hiddenSignInShown
	}
	return out
}

// blindCommand and offlineViewer match what asks a service of the system that the
// sandbox closes, the second only without network. These programs then answer with
// nothing, or with something wrong, and often exit with 0.
var (
	blindCommand  = regexp.MustCompile(`(?:^|[;|&(\n])\s*(launchctl|diskutil|crontab|networksetup|ipconfig|mdfind|dscl|tmutil|kextstat)(?:\s|$)`)
	offlineViewer = regexp.MustCompile(`(?:^|[;|&(\n])\s*(?:ifconfig|route|arp|scutil|nettop)(?:\s|$)`)
)

func explainBlind(out CallOutput, command string, policy *sandbox.Policy) CallOutput {
	if policy == nil {
		return out
	}
	if m := blindCommand.FindStringSubmatch(command); m != nil {
		out.Content += "\n[The sandbox keeps the system from answering " + m[1] + ", so what it says here, or that it says nothing, is no answer. " +
			"Find it out another way, or ask the user to send the command as their own, on a line that starts with \"!\".]"
	}
	if !policy.AllowNetwork && offlineViewer.MatchString(command) {
		out.Content += "\n" + offlineNote
	}
	return out
}

// persistOffer is the prefixes an approval dialog offers to stop asking about.
// Every background start asks, so a saved rule could not be honoured for one.
func persistOffer(auth *agent.Authorizer, plan agent.ShellPlan, background bool) []string {
	if background {
		return nil
	}
	return auth.PersistPreview(plan)
}

func backgroundCapacityError() CallOutput {
	return CallOutput{
		Content: fmt.Sprintf(
			"bash: cannot start background process: maximum %d background processes are already running; inspect them with bash_output or stop finished/unneeded ones with bash_kill",
			MaxRunningBackground,
		),
		Summary: fmt.Sprintf("limit reached (%d running)", MaxRunningBackground),
		IsError: true,
	}
}

// UserCommand is what a command the user ran in bash mode printed, each
// stream cut like bash tool output, and its exit code. Stderr ends with a
// bracketed note when the command timed out or hit the output cap.
type UserCommand struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunUserCommand runs cmd as the user typed it in bash mode. Only the user's
// keystrokes reach it, never the model, so it runs as their own shell would:
// no permission rules, no prompt, no OS sandbox, and the environment kode was
// started with minus kode's own API keys (config.UserShellEnv). It keeps the
// bash tool's process handling: the same shell in its own process group in the
// session's worktree, stdin from /dev/null, the default timeout, the output
// caps and truncation. When ctx ends first, the process group is killed and
// ctx's error comes back with what it printed so far.
func (r *Registry) RunUserCommand(ctx context.Context, cmd string) (UserCommand, error) {
	// Not the registered tool: taking bash away from the model leaves the
	// user's own commands alone.
	return (&shellTool{state: r.fsState}).runUser(ctx, cmd, r.truncator)
}

// CheckCommand is a command that kode runs for itself, to see whether what its
// agents did is right.
type CheckCommand struct {
	Command string
	// Workspace is where it runs: a worktree of the session's repository.
	Workspace config.WorkspacePaths
	// Asker is on whose behalf the user is asked, where its mode makes it ask.
	// Without one the user has agreed to the command already.
	Asker   *AgentContext
	Network bool // it may use the network
	// AsksNetwork has Asker get the permission for the network, too, where the command
	// does not show that it needs it. It says why, for whoever decides.
	AsksNetwork string
	Timeout     time.Duration
}

// OfflineFailure is what a command printed that looks like that of one that needs the
// network, or "". On macOS a test that opens a port on this machine prints it, too.
func OfflineFailure(output string) string {
	return offlineFailure.FindString(textutil.TailUTF8(output, offlineCheckTail))
}

// RunCheck runs a command, never outside the OS sandbox. A command that fails or
// takes too long is a result and no error.
func (r *Registry) RunCheck(ctx context.Context, c CheckCommand) (exitCode int, output string, err error) {
	st := r.fsState
	if !st.sandboxStatus.Available {
		return 0, "", errors.New("there is no OS sandbox to run commands in")
	}
	if c.Asker != nil {
		plan := c.Asker.Authorizer.EvaluateShell(c.Command)
		if c.AsksNetwork != "" {
			plan = c.Asker.Authorizer.WithNetwork(plan)
			plan.Reason += ": " + c.AsksNetwork
		}
		if plan.Decision == agent.DecisionDeny {
			return 0, "", errors.New("command denied by policy: " + plan.Reason)
		}
		if plan.Decision == agent.DecisionAsk {
			_, denied, err := (&shellTool{state: st}).approveShellCommand(ctx, *c.Asker, c.Command, plan, false, c.AsksNetwork != "")
			if denied != nil {
				err = errors.New(denied.Content)
			}
			if err != nil {
				return 0, "", err
			}
			c.Network = plan.NeedsNetwork
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	spec := procgroup.DefaultShell().Spec(c.Command, c.Workspace.WorktreeRoot, childEnv(st.cfg, c.Workspace))
	spec.KeepEnds = true
	policy := sandbox.DefaultPolicy(c.Workspace, c.Network)
	policy.AddedDirs = c.Workspace.AddedDirs
	policy.ReadOnlyPaths = append(policy.ReadOnlyPaths, st.defaultAuth.SkillDirs()...)
	res, err := st.runner(ctx, spec, &policy)
	output = strings.TrimSpace(string(res.Stdout) + "\n" + string(res.Stderr))
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return -1, output + fmt.Sprintf("\n[stopped after %s]", c.Timeout), nil
	}
	return res.ExitCode, output, err
}

// outputCutNote follows output that was too long to keep in memory.
var outputCutNote = fmt.Sprintf("over %d MiB of output: the middle is left out", procgroup.MaxOutputBytes>>20)

func (t *shellTool) runUser(ctx context.Context, cmdStr string, trunc *Truncator) (UserCommand, error) {
	cmdStr = strings.TrimSpace(cmdStr)
	if cmdStr == "" {
		return UserCommand{}, errors.New("command is empty")
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultShellTimeout)
	defer cancel()
	res, err := t.state.runner(runCtx, procgroup.Spec{
		Path:     procgroup.DefaultShell().Name,
		Args:     []string{"-c", cmdStr},
		Dir:      t.state.ws.WorktreeRoot,
		Env:      config.UserShellEnv(t.state.cfg),
		KeepEnds: true,
	}, nil)

	var notes []string
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil && runCtx.Err() != nil:
		notes, err = append(notes, fmt.Sprintf("command timed out after %s", defaultShellTimeout)), nil
	case err != nil:
		return UserCommand{}, fmt.Errorf("run command: %w", err)
	}
	if res.Truncated {
		notes = append(notes, outputCutNote)
	}
	stderr := strings.TrimRight(string(res.Stderr), "\n")
	for _, n := range notes {
		stderr = strings.TrimLeft(stderr+"\n["+n+"]", "\n")
	}
	return UserCommand{
		Stdout:   trunc.Truncate("bash", strings.TrimRight(string(res.Stdout), "\n")),
		Stderr:   trunc.Truncate("bash", stderr),
		ExitCode: res.ExitCode,
	}, err
}

// approveShellCommand asks whether a command may run. denied is what the model reads when it
// may not, and folder one outside the workspace that a person has opened to it.
func (t *shellTool) approveShellCommand(
	ctx context.Context,
	ac AgentContext,
	cmdStr string,
	plan agent.ShellPlan,
	runInBackground, forcedAsk bool,
) (folder string, denied *CallOutput, err error) {
	if !ui.CanAsk(ctx, t.state.approver) {
		return "", &CallOutput{
			Content: fmt.Sprintf("command requires interactive approval (%s) and no one can approve it here. "+
				"Retry with a form that runs without approval: commands already run in the workspace root, "+
				"so run verification directly (for example `go test ./...`); `cd <dir-inside-workspace> && ...`, "+
				"pipes to head/tail and `2>&1` are allowed. Avoid redirection to files, background operators, "+
				"command substitution, inline environment assignments and paths outside the workspace.",
				plan.Reason),
			Summary: "approval required",
			IsError: true,
		}, nil
	}

	preview := persistOffer(ac.Authorizer, plan, runInBackground)
	sandboxed := t.state.sandboxStatus.Available
	allowReadDir := ""
	if sandboxed && !forcedAsk && !runInBackground && len(preview) == 0 {
		allowReadDir = plan.AllowReadDir
	}
	reason := plan.Reason
	if runInBackground && ac.Authorizer.Mode() != agent.ModeAuto && !strings.Contains(reason, backgroundReason) {
		reason += "; " + backgroundReason
	}
	if plan.NeedsNetwork && !strings.Contains(reason, "network") {
		reason += "; it gets network access"
	}
	if sandboxed && ac.Authorizer.Mode() != agent.ModeAuto && agent.WritesOutside(plan.Reason) {
		if !runInBackground {
			folder = t.state.folderFor(ctx, ac.Authorizer, cmdStr, plan.Reason)
		}
		if folder != "" { // the folder as it really is, and first: a long reason is cut
			reason = "it writes in " + folder + ", and a yes opens that folder to this one command"
		} else {
			reason += yesDoesNotHelp
		}
	}
	if ac.Authorizer.Mode() == agent.ModeAuto {
		// Auto mode asks only for what the sandbox cannot contain or a rule
		// asks for; the dialog says so.
		reason = "critical in auto mode: " + reason
	}
	t.state.hooks.NotifyApprovalNeeded(ctx, "bash requires approval: "+cmdStr)
	res, err := t.state.approver.ApproveShell(ctx, ui.ShellPrompt{
		AgentName:        ac.Name,
		IsSubagent:       ac.IsSubagent,
		Command:          cmdStr,
		Reason:           reason,
		PersistPrefixes:  preview,
		CanPersistPrefix: len(preview) > 0,
		AllowReadDir:     allowReadDir,
		// Without the OS sandbox every command is asked for, whatever the policy says.
		Recheck: func() bool {
			return sandboxed && !forcedAsk && !runInBackground && ac.Authorizer.Reevaluate(cmdStr).Decision == agent.DecisionAllow
		},
	})
	if err != nil {
		return "", nil, fmt.Errorf("bash: approval: %w", err)
	}
	if !res.Approved {
		msg := "command was not approved"
		if res.Feedback != "" {
			msg += "; feedback: " + res.Feedback
		}
		return "", &CallOutput{
			Content:      msg,
			Summary:      "rejected",
			IsError:      true,
			UserRejected: true,
			Feedback:     res.Feedback,
		}, nil
	}
	if res.Choice == ui.ChoicePersist {
		if len(preview) > 0 {
			_ = ac.Authorizer.PersistShellPrefixes(plan.PersistPrefixes)
		} else if allowReadDir != "" {
			_ = ac.Authorizer.AllowReadDir(allowReadDir)
		}
	}
	if folder != "" && (!res.ByPerson || t.state.folderFor(ctx, ac.Authorizer, cmdStr, plan.Reason) != folder) {
		folder = ""
	}
	return folder, nil, nil
}

// maxPrintedBytes is how much of the output of a command is kept for ctrl+o.
const maxPrintedBytes = 64 << 10

func executeShellSpec(
	runCtx context.Context,
	timeout time.Duration,
	runner CommandRunner,
	spec procgroup.Spec,
	policy *sandbox.Policy,
) CallOutput {
	started := time.Now()
	res, runErr := runner(runCtx, spec, policy)
	elapsed := time.Since(started)
	printed := textutil.TailUTF8(combineProcessStreams(res, ""), maxPrintedBytes)

	if runErr != nil {
		if runCtx.Err() != nil {
			return CallOutput{
				Content: combineProcessStreams(res, fmt.Sprintf("command timed out after %s", timeout)),
				Printed: printed,
				Summary: fmt.Sprintf("timeout, %.1fs", elapsed.Seconds()),
				IsError: true,
			}
		}
		return CallOutput{
			Content: fmt.Sprintf("execute command failed: %v", runErr),
			Summary: "exec error",
			IsError: true,
		}
	}

	statusNote := ""
	if res.Truncated {
		statusNote = outputCutNote
	}
	body := combineProcessStreams(res, statusNote)
	if res.ExitCode != 0 {
		return CallOutput{
			Content: fmt.Sprintf("exit code %d\n%s", res.ExitCode, body),
			Printed: printed,
			Summary: fmt.Sprintf("exit %d", res.ExitCode), // how long it took is shown for every tool
			IsError: true,
		}
	}
	if body == "" {
		body = "(no output)"
	}
	return CallOutput{
		Content: body,
		Printed: printed,
		Summary: fmt.Sprintf("Done, %.1fs", elapsed.Seconds()),
	}
}

func combineProcessStreams(res procgroup.Result, note string) string {
	stdout := strings.TrimRight(plainOutput(string(res.Stdout)), "\n")
	stderr := strings.TrimRight(plainOutput(string(res.Stderr)), "\n")

	var parts []string
	if stdout != "" {
		parts = append(parts, stdout)
	}
	if stderr != "" {
		if stdout != "" {
			parts = append(parts, "stderr:\n"+stderr)
		} else {
			parts = append(parts, stderr)
		}
	}
	if note != "" {
		parts = append(parts, "["+note+"]")
	}
	return strings.Join(parts, "\n")
}

// terminalSequence matches what colors text, moves the cursor or sets a title.
var terminalSequence = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b\n]*(?:\x07|\x1b\\\\)|[@-Z\\\\^_])")

// plainOutput is program output as it would be left on a screen: without
// colors, and with only the last state of a line that a progress bar redrew.
// Text with no other line ends than CR is a file of that kind.
func plainOutput(s string) string {
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = terminalSequence.ReplaceAllString(s, "")
	}
	switch {
	case strings.IndexByte(s, '\r') < 0:
		return s
	case strings.IndexByte(s, '\n') < 0:
		return strings.ReplaceAll(s, "\r", "\n")
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		lines[i] = line[strings.LastIndexByte(line, '\r')+1:]
	}
	return strings.Join(lines, "\n")
}
