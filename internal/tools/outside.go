package tools

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A command runs outside the OS sandbox only when a person has read it and said yes, once or
// for its kind until the session ends. No rule and no second model can say it for them.

const (
	outsideReason    = "it runs outside the OS sandbox, with your keys, the network and all your rights"
	outsideReadsAlso = ", and can read what deny_paths hides"
	unaskedOutside   = "kode: ran outside the sandbox, as you agreed for this session"
	handItOver       = ". In that answer give them the command on a line that starts with \"!\", to send it themselves"
	nobodyLetsItOut  = "Only the user can let a command out of the sandbox, and nobody is here to ask. Go on without it, and in your answer give them the command on a line that starts with \"!\", to send it themselves."

	runItOutside = "run it again with \"outside\": true. The user is asked then, and their yes is enough, so ask nothing in words first."

	signInNote = "[The sandbox keeps your commands from the user's keys and sign-ins, such as those of git, gh, ssh, kubectl, docker and aws. " +
		"If this command needs them, " + runItOutside + "]"
	keysNote = "[The sandbox hides this place from your commands, as keys and settings of other programs are kept there. " +
		"A program that stops only because it cannot read its own settings may go on without them with HOME=$TMPDIR in front of the command; yarn does not, as it looks in every folder above the project, too. If the command needs them, " + runItOutside + "]"
)

// contained reports whether the commands of the agent that auth is for run in the sandbox.
func (s *sharedFSState) contained(auth *agent.Authorizer) bool {
	return s.sandboxStatus.Available && !auth.SandboxOff()
}

// usersEnv is the environment of a command that runs outside the sandbox: that of one the
// user types themselves, but without the places in PATH where commands of the agent can
// write. It could have put a kubectl of its own there. $TMPDIR stays the one that the agent
// knows, as a command inside the sandbox may have left there what this one needs.
func (s *sharedFSState) usersEnv() []string {
	env := withChildTmpDir(config.UserShellEnv(s.cfg), s.ws.SandboxTmpDir)
	dirs := slices.DeleteFunc(filepath.SplitList(sandbox.EnvValue(env, "PATH")), func(dir string) bool {
		return s.agentWrites(dir)
	})
	return append(env, "PATH="+strings.Join(dirs, string(filepath.ListSeparator)))
}

// shellQuestion is what a person is asked about a command.
type shellQuestion struct {
	command    string
	background bool
	terminal   bool
	forced     bool     // the policy alone would allow it
	outside    bool     // it is to run outside the sandbox
	kinds      []string // the prefixes that a yes can cover for the session, when outside
}

// settle has everything beside the policy say its part about a command: whether it is to run
// outside the sandbox, what deny_paths hides from it, hooks, and that it goes on in the
// background. plan then says whether a person is asked, and the question what about.
func (t *shellTool) settle(ctx context.Context, call *shellCall, plan *agent.ShellPlan) (q shellQuestion, hidden []string, err error) {
	args, auth := call.args, call.ac.Authorizer
	q = shellQuestion{command: args.Command, background: args.RunInBackground, terminal: call.size != nil, outside: t.goesOutside(ctx, call)}
	if q.outside {
		var agreed bool
		*plan = agent.ShellPlan{Decision: agent.DecisionAsk, Reason: t.outsideReason(args.Command, *plan)}
		if q.kinds, agreed = auth.Outside(args.Command); agreed && !t.state.ownSettings() && !t.state.ownPrograms() {
			plan.Decision = agent.DecisionAllow
		}
	}
	hidden, unlisted, err := t.hideDenied(ctx, call.ac, plan)
	if err != nil {
		return q, nil, err
	}
	copied, err := t.askAboutGit(ctx, auth, plan)
	if err != nil {
		return q, nil, err
	}
	// The policy alone would allow what is forced; the dialog must not approve it by
	// re-checking the policy. A PreToolUse "ask" shares the policy's dialog, which names
	// both reasons.
	q.forced = call.asksNetwork || unlisted || copied || q.outside
	if askReason := hookForceAskFromContext(ctx); askReason != "" && plan.Decision != agent.DecisionDeny {
		if plan.Decision == agent.DecisionAllow {
			plan.Decision, plan.Reason = agent.DecisionAsk, ""
		}
		plan.Reason = HookAskReason(askReason, plan.Reason)
		q.forced = true
	}
	// A background process outlives the turn, so a person is asked. In auto mode
	// it is enough that it stays in the sandbox and ends with the session.
	if q.background && plan.Decision == agent.DecisionAllow && !auth.Mode().GoesAlone() {
		plan.Decision, plan.Reason = agent.DecisionAsk, backgroundReason
		q.forced = true
	}
	// Where the system has no sandbox, nothing runs without a person saying yes, whatever
	// the authorizer decided. Who has turned it off has said so for all commands.
	if !t.state.sandboxStatus.Available && !auth.SandboxOff() {
		plan.Decision = agent.DecisionAsk
		const note = "OS sandbox unavailable: the command would run unsandboxed"
		if !strings.Contains(plan.Reason, "sandbox") {
			plan.Reason = strings.TrimPrefix(plan.Reason+"; "+note, "; ")
		}
	}
	return q, hidden, nil
}

var namesGit = regexp.MustCompile(`\bgit\b`)

// outsideReason is why a command asks that is to run outside the sandbox: what that means,
// and what the policy says of the command itself.
func (t *shellTool) outsideReason(command string, plan agent.ShellPlan) string {
	reason := outsideReason
	if len(t.state.cfg.Permissions.DenyPaths) > 0 {
		reason += outsideReadsAlso
	}
	if namesGit.MatchString(command) {
		reason += "; git also runs the hooks of this repository"
	}
	if plan.Decision == agent.DecisionAsk && plan.Reason != "" && !strings.HasSuffix(plan.Reason, agent.NotAllowedYet) {
		reason += "; " + plan.Reason
	}
	return reason
}

// settingsVariable matches variables that say where the clients that a person can agree to for
// the session, and the git that they run, have their settings. usualSettings is where those
// are without one, from the home of the user.
var (
	settingsVariable = regexp.MustCompile(`^(?:HOME|KUBECONFIG|KUBERC|DOCKER_CONFIG|DOCKER_CERT_PATH|GH_CONFIG_DIR|` +
		`HELM_(?:CONFIG_HOME|DATA_HOME|CACHE_HOME|PLUGINS|REPOSITORY_CONFIG|REGISTRY_CONFIG)|` +
		`XDG_(?:CONFIG|DATA|CACHE)_HOME|GIT_(?:DIR|CONFIG_GLOBAL|CONFIG_SYSTEM|EXEC_PATH))$`)
	usualSettings = []string{
		".kube/config", ".kube/kuberc", ".docker/config.json", ".config/gh/config.yml", ".config/gh/hosts.yml", ".gitconfig", ".config/git/config",
	}
)

// ownSettings reports whether such a client would find its settings where commands of the
// agent can write. They could name a program to run, so no kind of command is agreed to then.
func (s *sharedFSState) ownSettings() bool {
	var places []string
	for _, kv := range config.UserShellEnv(s.cfg) {
		if name, value, _ := strings.Cut(kv, "="); settingsVariable.MatchString(name) {
			places = append(places, filepath.SplitList(value)...)
		}
	}
	for _, p := range usualSettings {
		places = append(places, filepath.Join(s.ws.UserHomeDir, p))
	}
	return slices.ContainsFunc(places, func(p string) bool {
		if p == "" {
			return false
		}
		return s.agentWrites(p)
	})
}

// ownPrograms reports whether one of the programs that a person can agree to for the
// session, or that may stand behind one, would be one that the agent can write, or a shim of
// a version manager, which has a file of the project say what runs.
func (s *sharedFSState) ownPrograms() bool {
	dirs := filepath.SplitList(sandbox.EnvValue(s.usersEnv(), "PATH"))
	return slices.ContainsFunc([]string{"kubectl", "helm", "gh", "docker", "git", "head", "tail", "wc", "grep"}, func(name string) bool {
		for _, dir := range dirs {
			if p := filepath.Join(dir, name); isFile(p) {
				return s.agentWrites(p) || slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "shims")
			}
		}
		return false
	})
}

// usersShell is where the shell for a command outside the sandbox is. By its name alone it
// would be looked for in the PATH of kode, which may have a directory of the project.
func (s *sharedFSState) usersShell(env []string) string {
	name := procgroup.DefaultShell().Name
	for _, dir := range filepath.SplitList(sandbox.EnvValue(env, "PATH")) {
		if p := filepath.Join(dir, name); isFile(p) && !s.agentWrites(p) {
			return p
		}
	}
	return filepath.Join("/bin", name)
}

func isFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// agentWrites reports whether p, once its links are followed, lies where commands in the
// sandbox can write. A relative path does, as it is one of the worktree.
func (s *sharedFSState) agentWrites(p string) bool {
	if !filepath.IsAbs(p) {
		return true
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	own := append([]string{s.ws.WorktreeRoot, s.ws.ProjectRoot, s.ws.ProjectStateDir, s.ws.SandboxTmpDir}, s.ws.AddedDirs...)
	return slices.ContainsFunc(own, func(dir string) bool { return holds(dir, p) })
}

// goesOutside reports whether a command is to run outside the sandbox: when the model asks
// for that, and when a person is asked about it anyway and the sandbox would stop it after
// their yes. What a person has read and agreed to has to work.
func (t *shellTool) goesOutside(ctx context.Context, call *shellCall) bool {
	switch auth := call.ac.Authorizer; {
	case !t.state.contained(auth) || auth.StaysInside():
		return false
	case call.args.Outside:
		return true
	case call.plan.Decision != agent.DecisionAsk || auth.Mode() == agent.ModeAuto || !ui.CanAsk(ctx, t.state.approver):
		return false
	case agent.SignsIn(call.args.Command):
		return true
	default:
		return agent.WritesOutside(call.plan.Reason) && t.state.folderFor(ctx, auth, call.args.Command, call.plan.Reason) == ""
	}
}

// word is the question about a command, and the folder that a yes opens to it.
func (t *shellTool) word(ctx context.Context, ac AgentContext, q shellQuestion, plan agent.ShellPlan) (prompt ui.ShellPrompt, folder string) {
	auto, sandboxed := ac.Authorizer.Mode().GoesAlone(), t.state.contained(ac.Authorizer)
	reason := plan.Reason
	if q.background && !auto && !strings.Contains(reason, backgroundReason) {
		reason += "; " + backgroundReason
	}
	if plan.NeedsNetwork && !strings.Contains(reason, "network") {
		reason += "; it gets network access"
	}
	if sandboxed && !auto && !q.outside && !q.background {
		if folder = t.state.folderFor(ctx, ac.Authorizer, q.command, plan.Reason); folder != "" { // as it really is, and first: a long reason is cut
			reason = "it writes in " + folder + ", and a yes opens that folder to this one command"
		}
	}
	if ac.Authorizer.Mode() == agent.ModeAuto && !q.outside {
		// Auto mode asks only for what the sandbox cannot contain or a rule
		// asks for; the dialog says so.
		reason = "critical in auto mode: " + reason
	}
	prompt = ui.ShellPrompt{
		AgentName:       ac.Name,
		IsSubagent:      ac.IsSubagent,
		Command:         q.command,
		Reason:          reason,
		Outside:         q.outside,
		Terminal:        q.terminal,
		Background:      q.background,
		Network:         plan.NeedsNetwork,
		Unheld:          !sandboxed || q.outside,
		PersistPrefixes: persistOffer(ac.Authorizer, plan, q.background),
		// Without the OS sandbox every command is asked for, whatever the policy says.
		Recheck: func() bool {
			return sandboxed && !q.forced && !q.background && ac.Authorizer.Reevaluate(q.command).Decision == agent.DecisionAllow
		},
	}
	if q.outside {
		prompt.PersistPrefixes = q.kinds
		if len(q.kinds) > 0 {
			prompt.GrantScope = "`" + strings.Join(q.kinds, "`, `") + "` commands outside the sandbox in this session"
		}
	}
	prompt.CanPersistPrefix = len(prompt.PersistPrefixes) > 0
	if sandboxed && !q.forced && !q.background && !prompt.CanPersistPrefix {
		prompt.AllowReadDir = plan.AllowReadDir
	}
	return prompt, folder
}

// needsSignIn matches commands that use a sign-in of the user, which the sandbox hides
// (DefaultPolicy), and signInFailure what they print without one: the exit code is that of
// the last command, such as the tail in "git push 2>&1 | tail". They only choose when to
// add signInNote.
var (
	needsSignIn = regexp.MustCompile(`(?:^|[;|&(\n]|\bsudo\s)\s*(?:gh|glab|ssh|scp|sftp|kubectl|helm|docker|aws|gcloud|az)\s|` +
		`\bgit\b(?:[^|;&\n]|\\\n)*\s(push|pull|fetch|clone|ls-remote|(?:remote|submodule)\b[^|;&\n]*\supdate)\b`)
	signInFailure = regexp.MustCompile(`(?i)permission denied \(|host key verification failed|could not read (?:username|password)|authentication failed|` +
		`\b(?:gh|glab) auth login\b|\.kube/config|docker daemon|unable to locate credentials`)
)

// refusedKeys reports whether output tells of a file that the sandbox hides from every
// command because keys are kept there. kode's own directory is another matter: nothing in
// it is for a command.
func (s *sharedFSState) refusedKeys(output string) bool {
	places := slices.DeleteFunc(s.sandboxPolicy(false).DenyReadPaths, func(p string) bool {
		return pathguard.LexicallyWithin(s.ws.HomeDir, p) || pathguard.LexicallyWithin(p, s.ws.HomeDir)
	})
	for line := range strings.SplitSeq(output, "\n") {
		p := namedPath.FindString(line)
		if p != "" && refusedAccess.MatchString(line) && slices.ContainsFunc(places, func(place string) bool { return pathguard.LexicallyWithin(place, p) }) {
			return true
		}
	}
	return false
}

const homeProgramNote = "[The user's shell, login, git or another agent runs this file of their home by itself, so your commands find it read-only. " +
	"Change it with edit_file or write_file, which ask the user.]"

// refusedProgram reports whether output tells of one of config.HomePrograms that the sandbox
// did not let the command change.
func (s *sharedFSState) refusedProgram(output string, policy *sandbox.Policy) bool {
	if len(policy.NoWritePaths) == 0 {
		return false
	}
	for line := range strings.SplitSeq(output, "\n") {
		if refusedAccess.MatchString(line) && slices.ContainsFunc(policy.NoWritePaths, func(p string) bool {
			rel, ok := pathguard.LexicalRel(s.ws.UserHomeDir, p)
			return ok && strings.Contains(line, rel)
		}) {
			return true
		}
	}
	return false
}

// saysOutside tells the user of a command that left the sandbox without a question.
func saysOutside(out CallOutput, unasked bool) CallOutput {
	if unasked {
		out.Printed = strings.TrimRight(out.Printed, "\n") + "\n" + unaskedOutside
	}
	return out
}

func explainSignIn(out CallOutput, command string, policy *sandbox.Policy) CallOutput {
	if policy != nil && needsSignIn.MatchString(command) && (out.IsError || signInFailure.MatchString(nearEnds(out.Content))) {
		out.Content += "\n" + signInNote
		out.Printed += "\n" + hiddenSignInShown
	}
	return out
}
