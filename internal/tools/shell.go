package tools

import (
	"bytes"
	"cmp"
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
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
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
	Outside         bool   `json:"outside,omitempty"`
}

type shellTool struct {
	state      *sharedFSState
	inTerminal bool // its programs get a terminal, see terminalStartTool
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
    },
    "outside": {
      "type": "boolean",
      "description": "Ask the user to run it outside the sandbox, with their keys and rights: for kubectl, docker, ssh, gh or git push."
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
	raw         json.RawMessage
	args        shellArgs
	ac          AgentContext
	plan        agent.ShellPlan
	asksNetwork bool          // the model says so, and the command does not show it
	movedTmp    bool          // see tmpInside
	size        *terminalSize // of the terminal that it runs in, nil without one
	approved    bool          // nothing keeps it from running any more
}

func (t *shellTool) check(ctx context.Context, raw json.RawMessage) (call shellCall, denied *CallOutput) {
	call.raw = raw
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
		return call, &CallOutput{Content: "background processes are blocked in plan/read-only mode" + PlanModeEnds, Summary: "denied", IsError: true}
	}
	call.ac.Authorizer = call.ac.Authorizer.PinSandbox()
	call.plan = call.ac.Authorizer.EvaluateShell(call.args.Command)
	if t.inTerminal {
		call.plan = call.ac.Authorizer.EvaluateInTerminal(call.args.Command)
	}
	if moved, made, words := tmpInside(call.args.Command, t.state.ws.SandboxTmpDir); moved != call.args.Command && t.state.contained(call.ac.Authorizer) && !call.args.Outside {
		plan := call.ac.Authorizer.EvaluateShell(moved)
		if plan.Decision == agent.DecisionAllow && (made || call.plan.Decision != agent.DecisionAllow) ||
			plan.Decision == agent.DecisionAsk && (call.plan.Decision == agent.DecisionDeny || call.plan.Decision == agent.DecisionAsk && words) {
			call.args.Command, call.plan, call.movedTmp = moved, plan, true
		}
	}
	defer func() {
		if t.inTerminal { // what it will be told to open nobody knows yet, whoever agrees to its start
			call.plan.HideDenied, call.plan.Unseen = true, true
		}
	}()
	if call.plan.Decision == agent.DecisionDeny {
		return call, &CallOutput{Content: "command denied by policy: " + call.plan.Reason, Summary: "denied", IsError: true}
	}
	if call.args.Outside && call.ac.Authorizer.StaysInside() {
		return call, &CallOutput{Content: "command denied: " + agent.OutOfBounds + ": its commands stay in the sandbox", Summary: "denied", IsError: true}
	}
	if call.args.Network && !call.args.Outside && !call.plan.NeedsNetwork {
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

// HeldBySandbox is the HeldBy of what the sandbox refused.
const HeldBySandbox = "the sandbox"

// InTheWay is for a person, who reads what the command has printed and nothing of what the model is told.
const InTheWay = " · the sandbox is in the way"

// heldBySandbox is explained, which says more than what the command printed where the sandbox is why it
// failed.
func heldBySandbox(printed, explained CallOutput) CallOutput {
	if explained.IsError && explained.Content != printed.Content {
		explained.HeldBy = HeldBySandbox
		explained.Summary += InTheWay
	}
	return explained
}

func (t *shellTool) run(ctx context.Context, call *shellCall) (CallOutput, error) {
	args, ac, plan := call.args, call.ac, call.plan
	cmdStr := args.Command
	if args.RunInBackground && t.state.bg.AtCapacity() {
		return backgroundCapacityError(), nil
	}

	question, hidden, err := t.settle(ctx, call, &plan)
	if err != nil {
		return CallOutput{}, err
	}
	useDirectArgv := plan.Decision == agent.DecisionAllow && len(plan.DirectArgv) > 0
	folder := ""
	if plan.Decision == agent.DecisionAsk {
		opened, denied, err := t.approveShellCommand(ctx, ac, question, plan)
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
		if denied := t.changedMeanwhile(ctx, call, question.outside); denied != nil {
			return *denied, nil
		}
		folder = opened
	}

	call.approved = true
	env := childEnv(t.state.cfg, t.state.ws)
	if ac.Authorizer.SandboxOff() {
		env = withChildTmpDir(config.UserShellEnv(t.state.cfg), t.state.ws.SandboxTmpDir)
	}
	if folder != "" {
		env = append(env, "PATH=/usr/bin:/bin") // the cp of the system, and none that lies in the workspace
	}
	if question.outside {
		env = t.state.usersEnv()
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
		if question.outside {
			spec.Path = t.state.usersShell(env)
		}
	}

	policy := t.commandPolicy(ac.Authorizer, cmdStr, plan.NeedsNetwork, args.RunInBackground, hidden)
	if question.outside {
		policy = nil
	}
	t.openPrograms(policy, ac.Authorizer, plan)
	if policy != nil && folder != "" {
		policy.ExtraWritePaths = append(policy.ExtraWritePaths, folder)
	}
	closedRoot := t.rootClosed(ctx, policy)
	tidy := func() {} // a command in the background goes on, and its folders with it
	if closedRoot {
		tidy = t.state.makeInRoot(ac.Authorizer, cmdStr)
	}

	unasked := question.outside && plan.Decision == agent.DecisionAllow
	if call.size != nil {
		out, err := t.startInTerminal(ctx, call, spec, policy, question.outside)
		return saysOutside(out, unasked), err
	}
	if args.RunInBackground {
		out, err := t.startBackground(ctx, args, spec, policy)
		return saysOutside(out, unasked), err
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
	labsAfter := t.state.watchLabs(ctx, cmdStr)
	out := executeShellSpec(runCtx, timeout, t.state.runner, spec, policy)
	tidy()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return CallOutput{}, ctxErr
	}
	out = heldBySandbox(out, t.state.explainHidden(explainOffline(explainBlind(explainSignIn(t.explainClosed(ctx, out, cmdStr, policy, env, closedRoot), cmdStr, policy), cmdStr, policy), policy), hidden))
	rules, shown := t.state.countAsRead(ctx, ac, out.Content, before)
	out.Rules, out.Text = rules+labsAfter(textutil.TailUTF8(out.Content, 16<<10)), shown > len(out.Content)/2
	out.Content = shorter(cmdStr, out.Content)
	if takesItsServer(cmdStr) {
		out.Content += endedWithItNote
	}
	rewritten()
	return saysOutside(out, unasked), nil
}

// openPrograms lets a command of plan, which may run, change those of config.HomePrograms that
// the yes to it was about. A script that changes one says so to nobody, and nobody has read what
// will be typed into a terminal. In auto mode the user has to have named it, too.
func (t *shellTool) openPrograms(policy *sandbox.Policy, auth *agent.Authorizer, plan agent.ShellPlan) {
	if policy == nil || plan.Decision != agent.DecisionAsk || t.inTerminal {
		return
	}
	policy.NoWritePaths = slices.DeleteFunc(policy.NoWritePaths, func(p string) bool {
		name, _ := pathguard.LexicalRel(t.state.ws.UserHomeDir, p)
		_, refusal := auth.CheckHomeEdit(p)
		return refusal == "" && slices.Contains(plan.Programs, filepath.ToSlash(name))
	})
}

// changedMeanwhile refuses a command that got its yes, as the user has made a rule against it or turned
// the sandbox on while the question was open.
func (t *shellTool) changedMeanwhile(ctx context.Context, call *shellCall, outside bool) *CallOutput {
	now := AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker).Authorizer
	if call.ac.Authorizer.SandboxOff() && !now.SandboxOff() && !outside {
		return &CallOutput{Content: "nothing ran: the user has turned the sandbox on while this was being decided. Run it again", Summary: "not run", IsError: true}
	}
	return t.Deny(ctx, call.raw)
}

// endedWithItNote is for a command that starts something with &. Without it a model
// started a web server that way, and then looked in the browser for what was wrong.
const endedWithItNote = "\n[what this command started with &, or as a daemon, has ended with it; run_in_background keeps a server running that stays in the foreground]"

// takesItsServer reports whether command starts something that should go on without it, and ends with it.
func takesItsServer(command string) bool {
	return agent.LeavesRunning(command) || daemonStart().MatchString(command)
}

// daemonStart matches servers that go on by themselves. They say that all is well, end with the
// command that has started them, and nobody finds them afterwards.
var daemonStart = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\bpg_ctl\b[^;|&\n]*\sstart\b|\b(?:redis|valkey)-server\b[^;|&\n]*--daemonize\s+yes|\bmongod\b[^;|&\n]*\s--fork\b|\bmysqld\b[^;|&\n]*\s--daemonize\b|` +
		`\bpm2\s+start\b|\bgunicorn\b[^;|&\n]*\s(?:-D|--daemon)\b|\bmemcached\b[^;|&\n]*\s-d\b|\bphp-fpm\b[^;|&\n]*\s-D\b|\bapachectl\s+(?:-k\s+)?start\b|(?:^|[;&\n]\s*)nginx(?:\s+-[cp]\s+\S+)*\s*(?:$|[;&\n])`)
})

// atMost is n units, or most when that is less; a huge n must not overflow.
func atMost(n int, unit, most time.Duration) time.Duration {
	return time.Duration(min(n, int(most/unit))) * unit
}

// inPlace matches a command that writes into files it names: sed -i, perl -0pi,
// gofmt -w, a script with open(...).write, a redirection, cp.
var inPlace = regexp.MustCompile(`\s-\w*[iw]\b|\s--(?:write|fix|in-place)\b|\bwrite|[^0-9&]>|(?:^|[\s;|&(])(?:tee|cp|mv|patch|git (?:checkout|restore))\s`)

// ownChange is how long after its start a command counts as the one that changed a file:
// the user may save it while the tests behind a gofmt run, and that is news to the agent.
const ownChange = 3 * time.Second

// rewritten returns what to call after command has run: the files that the agent
// knew and that its own command names and changes are still known to it, so it need
// not read them again, or send a whole file twice. A file that somebody else has
// changed before is not known, and stays so.
//
// The change has to come within ownChange of the start.
func (s *sharedFSState) rewritten(ac AgentContext, command string) func() {
	started := time.Now()
	var known []changeTarget
	read := func(f changeTarget) (data []byte, ok bool) {
		data, _, exists, bad := s.readUnderPathLock(f.relPath, f.trackerKey)
		return data, exists && bad == nil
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
			if data, ok := read(f); ok && ac.ReadTracker.Matches(key, sha256Bytes(data)) {
				known = append(known, f)
			}
		}
	}
	return func() {
		for _, f := range known {
			info, err := os.Stat(f.trackerKey)
			if data, ok := read(f); ok && err == nil && info.ModTime().Sub(started) < ownChange {
				ac.ReadTracker.record(f.trackerKey, data, false)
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
			whole := len(output) <= smallOutputBytes && strings.Contains(output, strings.TrimSpace(string(texts[f])))
			ac.ReadTracker.record(f.trackerKey, texts[f], whole)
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
	id, err := t.state.bg.Start(ctx, args.Command, spec, policy, bgTimeout, nil)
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
var offlineFailure = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)could not resolve host|name resolution|nodename nor servname|ENOTFOUND|EAI_AGAIN|dns error|no such host|network is unreachable|failed to lookup address|(?:127\.0\.0\.1|localhost|\[::1\])\S*[^\n]*connection refused|command timed out after|All attempts to connect to|usable wildcard IP|No plugin found for prefix|UnknownHostException|(?:Socket|Bind|Connect)Exception(?: \(\d+\))?: (?:permission denied|operation not permitted)|\b(?:bind|listen|connect|socket)\b(?:[^\n]*\n){0,2}[^\n]*(?:operation not permitted|permission denied|\bEPERM\b|\bEACCES\b)`)
})

// offlineTail reaches over the stack trace that Go prints below such an error.
const offlineTail = 4000

// offlineCheckTail reaches over the results of the other packages, which a check of
// all tests prints after the one that failed.
const offlineCheckTail = 256 << 10

const offlineNote = "[This command had no network access, which a server on this machine needs too. If it needs that, run it again with \"network\": true, also when nobody is there: auto mode decides about it by itself.]"

// explainOffline tells the model of the sandbox what it would otherwise try
// again and again.
//
// An error of Rust that nobody has made readable tells only its kind, of a port as of a file.
func explainOffline(out CallOutput, policy *sandbox.Policy) CallOutput {
	tail := textutil.TailUTF8(out.Content, offlineTail)
	if policy != nil && !policy.AllowNetwork && !strings.HasSuffix(out.Content, offlineNote) && (offlineFailure().MatchString(tail) || strings.Contains(tail, "kind: PermissionDenied")) {
		out.Content += "\n" + offlineNote
	}
	return out
}

const moduleHomeNote = "[Your commands cannot write to the user's cache of downloaded modules, nor read settings with passwords. This project has a cache of its own from now on: " +
	"run the command again, with \"network\": true.]"

const javaTmpNote = "[Java does not know $TMPDIR, and the directory that it takes is closed to your commands. From now on it is told of $TMPDIR in this project, and says so on stderr each time it starts: run the command again.]"

// nestedSandbox matches what macOS prints for a program that starts a sandbox of
// its own, which it cannot do inside another.
var nestedSandbox = regexp.MustCompile(`sandbox_apply: Operation not permitted`)

const nestedSandboxNote = "[Your commands run in a sandbox already, so this program cannot start its own: " +
	"swift build, run and test take --disable-sandbox.]"

// noTerminal matches what programs print that find no pseudo-terminal: the sandbox has none.
var noTerminal = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)out of pty devices|no more ptys|you have too many files are open|(?:failed to|cannot|can't|could not) (?:create|allocate|open) (?:a )?pseudo-?terminal|\b(?:openpty|forkpty|posix_openpt)\b.{0,40}(?:denied|not permitted|failed|error)|/dev/ptmx.{0,40}(?:denied|not permitted)|(?:denied|not permitted).{0,40}/dev/ptmx`)
})

const noTerminalNote = "[Commands of the bash tool have no pseudo-terminal, also with script, expect or tmux. " +
	"terminal_start runs a program in one, shows you its screen, and terminal_type types into it. When you do not have it, look for it with tool_search.]"

// noViewer matches what the shell of macOS prints for a viewer of processes that the sandbox
// did not let out.
var noViewer = regexp.MustCompile(`(?i)operation not permitted: (?:/bin/|/usr/bin/|/usr/sbin/)?(?:ps|top|lsof)\b|\b(?:ps|top|lsof): operation not permitted`)

const noViewerNote = "[ps, top, lsof and pgrep see the processes of the machine only in a command that does nothing else: " +
	"with plain options, and behind them no more than filters such as grep, head and awk. Run the rest in another command.]"

// tsxSocket matches what tsx prints that may not open the socket over which it talks to what
// it has started.
var tsxSocket = regexp.MustCompile(`listen (?:EACCES|EPERM)[^\n]*/tsx-\d+/`)

const tsxSocketNote = "[tsx wants a socket of its own, which your commands have here only with the network. Without one this does the same: node --import tsx <file>, and for tests node --import tsx --test <files>.]"

// notAllowed is what a command prints that may not create a file. On some Linux
// systems none may in the root of the project, see sandbox.Status.Gap.
var notAllowed = regexp.MustCompile(`(?i)` + refusals)

// causedBy is where programs in Rust break the line between a place and what was wrong there.
var causedBy = regexp.MustCompile(`\s*\n\s*(?i:caused by|cause):\s+`)

// nearEnds is what is looked through of an output: of a command that wrote without end a look
// at all of it takes longer than the command did.
func nearEnds(output string) string {
	if len(output) <= 2*offlineCheckTail {
		return output
	}
	return textutil.TruncateUTF8(output, offlineCheckTail) + "\n" + textutil.TailUTF8(output, offlineCheckTail)
}

// rootClosed reports whether a command with policy can create nothing in the root of the project.
// On Linux that is so in the home of the user, as no mount can keep a file from being made there.
func (t *shellTool) rootClosed(ctx context.Context, policy *sandbox.Policy) bool {
	status := t.state.sandboxStatus
	return policy != nil && (status.Gap != nil && status.Gap(ctx) != "" || status.Backend == "landlock" && len(HomeSecretsBelow(t.state.ws)) > 0)
}

// explainClosed tells what to do about the places that the sandbox closes to a
// tool: nothing that the tool prints says that.
func (t *shellTool) explainClosed(ctx context.Context, out CallOutput, command string, policy *sandbox.Policy, env []string, closedRoot bool) CallOutput {
	said := nearEnds(out.Content)
	inOne := causedBy.ReplaceAllString(said, ": ")
	outside := t.state.refusedOutside(inOne, command, policy)
	switch {
	case policy == nil:
	case nestedSandbox.MatchString(said):
		out.Content += "\n" + nestedSandboxNote
	case !policy.SeeProcesses && noViewer.MatchString(said):
		out.Content += "\n" + noViewerNote
	case noTerminal().MatchString(said):
		out.Content += "\n" + noTerminalNote
	case t.state.refusedProgram(said, policy):
		out.Content += "\n" + homeProgramNote
	case sandbox.GiveJavaTmp(said, policy.ProjectTmpDir):
		out.Content += "\n" + javaTmpNote
	case sandbox.GiveModuleHome(said, policy, env):
		out.Content += "\n" + moduleHomeNote
	case gitRefused.MatchString(said):
		out.Content += "\n" + t.state.explainGit(ctx, command, said)
	case out.IsError && officeCommand.MatchString(command) && !officeSaidWhy.MatchString(said):
		out.Content += "\n" + officeNote(runtime.GOOS)
	case !policy.AllowNetwork && tsxSocket.MatchString(said):
		out.Content += "\n" + tsxSocketNote
	case noSharedMemory().MatchString(said):
		out.Content += "\n" + noSharedMemoryNote
	case noRoot.MatchString(said):
		out.Content += "\n" + noRootNote
	case pipRefused().MatchString(said):
		out.Content += "\n" + pipRefusedNote
	case t.state.refusedKeys(inOne) && !needsSignIn.MatchString(command):
		out.Content += "\n" + keysNote
		out.Printed += "\n" + hiddenSignInShown
	case outside != "":
		out.Content += "\n" + outside
		out.Printed += "\n" + closedOutsideShown
	case t.state.refusedTmp(inOne):
		out.Content += "\n" + closedTmpNote
	case closedRoot && (refusedInRoot(inOne, policy.WorktreeRoot, out.IsError) || firstTime(ctx, closedRootKey)):
		out.Content += "\n" + closedRootNote
	}
	return out
}

// commandPolicy is what the sandbox lets a command do, nil where there is none.
func (t *shellTool) commandPolicy(auth *agent.Authorizer, command string, network, background bool, hidden []string) *sandbox.Policy {
	if !t.state.contained(auth) {
		return nil
	}
	policy := t.state.sandboxPolicy(network)
	policy.SeeProcesses = !network && agent.ViewsProcesses(command)
	// Nobody could reach a server that goes on in a network of its own.
	policy.PrivateLoopback = !network && !background
	policy.DenyReadPaths = append(policy.DenyReadPaths, hidden...)
	return policy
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
			"Find it out another way, or " + runItOutside + "]"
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
	// Unseen says that no person has read the command: what deny_paths forbids is closed to
	// it then.
	Unseen  bool
	Timeout time.Duration
}

// OfflineFailure is what a command printed that looks like that of one that needs the
// network, or "". On macOS a test that opens a port on this machine prints it, too.
func OfflineFailure(output string) string {
	return offlineFailure().FindString(textutil.TailUTF8(output, offlineCheckTail))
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
			_, denied, err := (&shellTool{state: st}).approveShellCommand(ctx, *c.Asker, shellQuestion{command: c.Command, forced: c.AsksNetwork != ""}, plan)
			if denied != nil {
				err = errors.New(denied.Content)
			}
			if err != nil {
				return 0, "", err
			}
			c.Network = plan.NeedsNetwork
		}
	}
	var hidden []string
	if c.Unseen {
		if hidden, err = (&shellTool{state: st}).hiddenFromCheck(ctx, c.Command); err != nil {
			return 0, "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	spec := procgroup.DefaultShell().Spec(c.Command, c.Workspace.WorktreeRoot, childEnv(st.cfg, c.Workspace))
	spec.KeepEnds = true
	policy := sandbox.DefaultPolicy(c.Workspace, c.Network)
	policy.AddedDirs = c.Workspace.AddedDirs
	policy.ReadOnlyPaths = append(policy.ReadOnlyPaths, st.defaultAuth.SkillDirs()...)
	policy.DenyReadPaths = append(policy.DenyReadPaths, hidden...)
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
	res, err := t.state.usersRunner(runCtx, procgroup.Spec{
		Path:     procgroup.DefaultShell().Name,
		Args:     []string{"-c", cmdStr},
		Dir:      cmp.Or(t.state.ws.CWD, t.state.ws.WorktreeRoot),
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
	q shellQuestion,
	plan agent.ShellPlan,
) (folder string, denied *CallOutput, err error) {
	if q.outside && !ui.CanAsk(ctx, t.state.approver) {
		return "", &CallOutput{Content: nobodyLetsItOut, Summary: "approval required", IsError: true}, nil
	}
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

	prompt, folder := t.word(ctx, ac, q, plan)
	t.state.hooks.NotifyApprovalNeeded(ctx, "bash requires approval: "+q.command)
	res, err := t.state.approver.ApproveShell(ctx, prompt)
	if err != nil {
		return "", nil, fmt.Errorf("bash: approval: %w", err)
	}
	if q.outside && !res.ByPerson { // no rule, no hook and no second model can say it for them
		res.Approved = false
	}
	if !res.Approved {
		msg := "command was not approved"
		if res.Feedback != "" {
			msg += "; feedback: " + res.Feedback
			if q.outside && res.Feedback == ui.NobodyAnswered {
				msg += handItOver
			}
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
		switch {
		case q.outside:
			_ = ac.Authorizer.AllowOutside(prompt.PersistPrefixes)
		case len(prompt.PersistPrefixes) > 0:
			_ = ac.Authorizer.PersistShellPrefixes(plan.PersistPrefixes)
		case prompt.AllowReadDir != "":
			_ = ac.Authorizer.AllowReadDir(prompt.AllowReadDir)
		}
	}
	if folder != "" && (!res.ByPerson || t.state.folderFor(ctx, ac.Authorizer, q.command, plan.Reason) != folder) {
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
