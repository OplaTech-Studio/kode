package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	startTimeout = 30 * time.Second // until a session can be reached
	stopTimeout  = 10 * time.Second // for a session to save and end
	maxNameRunes = 60
	// lockScreenRunes is how much of a name a notification has, where anybody may read it.
	lockScreenRunes = 32
	// maxSessionLog is when the log of a session process starts anew.
	maxSessionLog = 1 << 20
)

// notTrustedError begins with the words that scripts look for.
type notTrustedError struct {
	refused bool // the user was asked and said no
}

func (e notTrustedError) Error() string {
	if e.refused {
		return "Workspace not trusted, so no session works in it in the background"
	}
	return "Workspace not trusted: run kode agents in it on a terminal and say yes"
}

// Is makes every notTrustedError the same for errors.Is.
func (notTrustedError) Is(target error) bool {
	_, ok := target.(notTrustedError)
	return ok
}

// launchSettings are the flags of a session that its next process needs again.
// The model, the permission mode and the limits are in the registry themselves.
type launchSettings struct {
	// Remote is set while remote control is on. Arrives is for the next process alone.
	Remote  bool     `json:"remote,omitempty"`
	Arrives *arrival `json:"arrives,omitempty"`

	AddDirs            []string `json:"add_dirs,omitempty"`
	Allow              []string `json:"allow,omitempty"`
	AllowedTools       []string `json:"allowed_tools,omitempty"`
	DisallowedTools    []string `json:"disallowed_tools,omitempty"`
	SystemPrompt       string   `json:"system_prompt,omitempty"`
	AppendSystemPrompt string   `json:"append_system_prompt,omitempty"`
	// Mode is the permission mode the session was started with. Its next process
	// never begins in a more permissive one.
	Mode agent.Mode `json:"mode"`
	// Program is what programHere said as the process started that runs now.
	Program string `json:"program,omitempty"`
}

// sessionOptions are the options that a process of session row runs with.
func sessionOptions(home string, row fleet.Session) (cliOptions, error) {
	var l launchSettings
	if err := json.Unmarshal(row.Launch, &l); err != nil {
		return cliOptions{}, fmt.Errorf("read the launch settings: %w", err)
	}
	return cliOptions{
		HomeDir: home, CWD: cmp.Or(row.CWD, row.Origin), SessionID: row.SessionID,
		ModelOverride: row.Model, EffortOverride: row.Effort,
		PermissionMode: string(stricterMode(l.Mode, agent.Mode(row.Mode))),
		AddDirs:        l.AddDirs, Allow: l.Allow, AllowedTools: l.AllowedTools, DisallowedTools: l.DisallowedTools,
		SystemPrompt: l.SystemPrompt, AppendSystemPrompt: l.AppendSystemPrompt,
		DialogQuiet: dialogQuiet, Remote: l.Remote, Arrives: l.Arrives,
	}, nil
}

// modesByPower lists the permission modes, the least permissive first.
var modesByPower = []agent.Mode{agent.ModePlan, agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModeBypass}

func stricterMode(a, b agent.Mode) agent.Mode {
	for _, m := range modesByPower {
		if m == a || m == b {
			return m
		}
	}
	return agent.ModeDefault
}

// supervisor starts, stops and removes background sessions. It is not a process:
// every kode that is asked to does it.
type supervisor struct {
	home  string
	store *fleet.Store
	// confirm asks the user, or is nil when nobody can answer.
	confirm func(ctx context.Context, title, question string, notes ...string) (bool, error)
	// confirmRisk is confirm for what may do harm; nil where confirm is.
	confirmRisk func(ctx context.Context, title, question string, notes ...string) (bool, error)
	// goesOn says that its questions are about a session that the user has before them and that goes
	// on without this terminal. A no leaves it there then.
	goesOn bool
	// launch starts the process of a session.
	launch func(ctx context.Context, row fleet.Session) error
	kill   func(pid int, sig syscall.Signal) error
	// patience is how long a session gets to save and end.
	patience time.Duration
	// extraEnv appends variables to spawned session processes (used by tests to
	// isolate per-test settings without mutating the process environment).
	extraEnv []string
}

func newSupervisor(home string) *supervisor {
	s := &supervisor{home: home, store: fleet.Open(home), kill: syscall.Kill, patience: stopTimeout}
	s.launch = s.startProcess
	return s
}

func (s *supervisor) Close() { _ = s.store.Close() }

// startProcess starts `kode __session` for row. The secrets of the environment go
// through a descriptor, so that no other process can read them.
func (s *supervisor) startProcess(ctx context.Context, row fleet.Session) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate own executable: %w", err)
	}
	env, err := config.PlanSessionEnv()
	if err != nil {
		return err
	}
	log, err := s.openLog(row.ID)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	if err := s.store.Launched(ctx, row.ID); err != nil {
		return err
	}
	dir := cmp.Or(row.CWD, row.Origin)
	if _, err := os.Stat(dir); err != nil {
		dir = s.store.Dir(row.ID) // it says itself what is missing
	}
	_, err = procgroup.StartDetached(ctx, procgroup.Spec{
		Path: exe, Args: []string{sessionCommand, row.ID}, Dir: dir, Env: append(slices.Clip(env.Keep), s.extraEnv...),
	}, log, config.SecretsFDEnv, env.Payload)
	if errors.Is(err, os.ErrNotExist) {
		err = fmt.Errorf("this kode was moved or removed while it ran, start it again: %w", err)
	}
	if err != nil {
		return errors.Join(err, s.store.NotLaunched(ctx, row.ID))
	}
	return nil
}

func (s *supervisor) logPath(id string) string { return filepath.Join(s.store.Dir(id), "log") }

func (s *supervisor) openLog(id string) (*os.File, error) {
	if err := os.MkdirAll(s.store.Dir(id), 0o700); err != nil {
		return nil, fmt.Errorf("create directory of session %s: %w", id, err)
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if info, err := os.Stat(s.logPath(id)); err == nil && info.Size() > maxSessionLog {
		flags |= os.O_TRUNC
	}
	return os.OpenFile(s.logPath(id), flags, 0o600)
}

// run makes sure that a process has the session and can be reached. With a
// fleet.OtherVersionError one has it, and only its end can be asked for.
func (s *supervisor) run(ctx context.Context, id string) (fleet.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	started, elsewhere := false, 0
	for {
		row, err := s.store.Find(ctx, id)
		if err != nil {
			return row, err
		}
		if row.Alive {
			err := fleet.AskToLook(ctx, row)
			if _, other := errors.AsType[*fleet.OtherVersionError](err); other {
				return row, err
			}
			if _, refused := errors.AsType[*fleet.RefusedError](err); err == nil || refused {
				return row, nil
			}
			// Whoever stops or removes a session has it for a moment, too.
			if elsewhere++; !openElsewhere(row) {
				elsewhere = 0
			}
			if elsewhere > 5 {
				return row, fmt.Errorf("session %s is open in another terminal", id)
			}
		}
		switch {
		case row.Alive, row.Starting(time.Now()):
		case started:
			return row, fmt.Errorf("session %s did not start: %s; kode logs %s says more", id, row.Summary, id)
		default:
			started = true
			if err := s.launch(ctx, row); err != nil {
				return row, err
			}
		}
		select {
		case <-ctx.Done():
			return row, fmt.Errorf("session %s cannot be reached; kode logs %s says more", id, id)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

// openElsewhere reports whether an interactive kode has the session, as after
// kode --resume, and not a process of its own.
func openElsewhere(row fleet.Session) bool {
	return row.Alive && row.PID == 0 && !row.Starting(time.Now())
}

// isUp reports whether the process that row names is the one that has the
// session. While the lease changes hands the row names none, or the one before,
// whose number a stranger may have by now.
func isUp(row fleet.Session) bool {
	if !row.Alive || row.PID <= 0 {
		return false
	}
	p, err := procgroup.Inspect(row.PID)
	return err == nil && p.Started == row.Birth
}

// settled waits until it is known which process has the session, or that none
// has.
func (s *supervisor) settled(ctx context.Context, row fleet.Session) (fleet.Session, error) {
	for deadline := time.Now().Add(startTimeout); row.Starting(time.Now()) || row.Alive && !isUp(row) && !openElsewhere(row); {
		if time.Now().After(deadline) {
			return row, fmt.Errorf("%s does not come up; kode logs %s says more", row.Name, row.ID)
		}
		select {
		case <-ctx.Done():
			return row, ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
		var err error
		if row, err = s.store.Find(ctx, row.ID); err != nil {
			return row, err
		}
	}
	return row, nil
}

// send gives a session a message and starts it when it has no process. Once the
// message is kept, it arrives exactly once: the error then says so.
func (s *supervisor) send(ctx context.Context, row fleet.Session, m fleet.Message) error {
	err := s.renew(ctx, row.ID)
	if err == nil {
		err = s.store.Send(ctx, row.ID, m)
	}
	if err != nil {
		return fmt.Errorf("not sent: %w", err)
	}
	if _, err := s.run(ctx, row.ID); err != nil {
		return fmt.Errorf("kept for the next start of the session: %w", err)
	}
	return nil
}

// awaitArrival waits for as long as patience until the session has taken the answer to a
// question. The error is fleet.ErrAnswered when it has another one, and without one arrived
// says whether it did; otherwise the answer is kept for it.
func (s *supervisor) awaitArrival(ctx context.Context, id, questionID string, patience time.Duration) (arrived bool, err error) {
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); {
		if arrived, err := s.store.AnswerArrived(ctx, id, questionID); arrived || err != nil {
			return arrived, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(answerPoll / 2):
		}
	}
	return false, nil
}

// stop ends the process of a session, which saves first, and the turn it is in.
func (s *supervisor) stop(ctx context.Context, row fleet.Session) (string, error) {
	said, err := s.end(ctx, row, fleet.AskToStop)
	if err != nil {
		return "", err
	}
	return said, s.store.WorkStopped(ctx, row.ID)
}

// end ends the process of a session: it is asked to first, and gets a signal when
// that does not help.
func (s *supervisor) end(ctx context.Context, row fleet.Session, ask func(context.Context, fleet.Session) error) (string, error) {
	row, err := s.settled(ctx, row)
	if err != nil {
		return "", err
	}
	if !row.Alive {
		return fmt.Sprintf("%s does not run; it %s", row.Name, standsAs(row.State)), nil
	}
	if openElsewhere(row) {
		return "", fmt.Errorf("%s is open in another terminal", row.Name)
	}
	limit := s.patience
	if ask(ctx, row) != nil {
		limit = time.Second // it ends already, is of another version, or hangs
	}
	for _, sig := range []syscall.Signal{0, syscall.SIGTERM, syscall.SIGKILL} {
		if sig != 0 {
			s.signal(ctx, row.ID, sig)
			limit = s.patience
		}
		release, err := s.waitForLease(ctx, row.ID, limit)
		if err == nil {
			release()
			return "stopped " + row.Name, nil
		}
		if !errors.Is(err, config.ErrLocked) {
			return "", err
		}
	}
	return "", fmt.Errorf("%s does not end", row.Name)
}

// signal sends sig to the process of a session if that is known for certain at
// this moment.
func (s *supervisor) signal(ctx context.Context, id string, sig syscall.Signal) {
	if row, err := s.store.Find(ctx, id); err == nil && isUp(row) {
		_ = s.kill(row.PID, sig)
	}
}

// yield has the process of a session end so that another one goes on with its
// turn: between two steps, or in the middle of one that takes too long.
func (s *supervisor) yield(ctx context.Context, row fleet.Session) error {
	row, err := s.run(ctx, row.ID)
	if _, other := errors.AsType[*fleet.OtherVersionError](err); err != nil && !other {
		return err
	}
	if fleet.AskToYield(ctx, row) == nil {
		if release, err := s.waitForLease(ctx, row.ID, s.patience); err == nil {
			release()
			return nil
		}
	}
	_, err = s.end(ctx, row, fleet.AskToYield) // the second time it is at once
	return err
}

func (s *supervisor) waitForLease(ctx context.Context, id string, limit time.Duration) (release func(), err error) {
	for deadline := time.Now().Add(limit); ; {
		if release, err = s.store.Hold(ctx, id); err == nil || !errors.Is(err, config.ErrLocked) || time.Now().After(deadline) {
			return release, err
		}
	}
}

// remove takes a session off the list. Its worktree goes only when nothing would
// be lost with it, and its transcript never does.
func (s *supervisor) remove(ctx context.Context, row fleet.Session) (string, error) {
	if row.Starting(time.Now()) {
		return "", fmt.Errorf("%s is starting; stop it first", row.Name)
	}
	release, err := s.store.Hold(ctx, row.ID)
	if errors.Is(err, config.ErrLocked) {
		return "", fmt.Errorf("%s still runs; stop it first", row.Name)
	}
	if err != nil {
		return "", err
	}
	defer release()
	said, dir := "took "+row.Name+" off the list", cmp.Or(row.Origin, row.CWD)
	if row.Worktree != "" {
		kept, err := s.putAway(ctx, row)
		if err != nil {
			kept = err.Error()
		}
		if kept != "" {
			said += fmt.Sprintf("; its copy stays, with %s: %s", kept, row.Worktree)
			dir = row.CWD // the conversation belongs to that one
		}
	}
	if err := s.store.Remove(ctx, row.ID); err != nil {
		return "", err
	}
	return said + " · " + resumeCommand(dir, memory.ShortSessionID(row.SessionID)) + " still opens its conversation", nil
}

// resumeCommand is what opens a conversation of dir from the shell that kode was started in: without
// --cwd it is found only from dir.
func resumeCommand(dir, id string) string {
	here, err := os.Stat(".")
	if there, statErr := os.Stat(dir); err == nil && statErr == nil && os.SameFile(here, there) {
		return "kode --resume " + id
	}
	return "kode --cwd " + shellQuoted(dir) + " --resume " + id
}

// shellQuoted is a path as the user can paste it into a shell.
func shellQuoted(path string) string {
	if quoted, err := syntax.Quote(path, syntax.LangBash); err == nil {
		return quoted
	}
	return path
}

// putAway removes the worktree of a session, or says why it stays. The
// conversation then belongs to the directory the session was started for.
func (s *supervisor) putAway(ctx context.Context, row fleet.Session) (kept string, err error) {
	a, err := newApp(cliOptions{HomeDir: s.home, CWD: row.Origin})
	if err != nil {
		return "", err
	}
	defer func() { _ = a.Close() }()
	if _, err := os.Stat(row.Worktree); !errors.Is(err, os.ErrNotExist) {
		wt, err := a.openTaskWorktree(ctx, row.Worktree)
		if err != nil {
			return "", err
		}
		wt.branch = "worktree-" + sessionWorktreeName(row.ID) // it may be on another one
		if kept, err = a.removeUnused(ctx, wt); kept != "" || err != nil {
			return kept, err
		}
	}
	if err := a.Sessions.Move(ctx, row.SessionID, a.Workspace.CWD, a.Workspace.WorktreeRoot); err != nil && !errors.Is(err, memory.ErrSessionNotFound) {
		return "", err
	}
	return "", nil
}

// respawn starts the process of a session anew, which goes on with what it was at.
func (s *supervisor) respawn(ctx context.Context, row fleet.Session) error {
	if row.Alive || row.Starting(time.Now()) {
		if err := s.yield(ctx, row); err != nil {
			return err
		}
	}
	_, err := s.run(ctx, row.ID)
	return err
}

// programHere tells the file of this kode from that of another version, "" when it cannot.
func programHere() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())
}

// waitsUnseen reports whether the session waits for its user, and no terminal shows it.
func waitsUnseen(row fleet.Session) bool {
	rests := []fleet.State{fleet.Idle, fleet.Completed, fleet.Failed, fleet.Stopped}
	return slices.Contains(rests, row.State) && !row.InTurn && row.AttachedBy == ""
}

// renew is called before somebody opens a session or writes to it. After an update its process is still
// the kode from before, which does not know what the new one can do, such as /remote-control. One that
// waits is started anew; one at work goes on as it is.
func (s *supervisor) renew(ctx context.Context, id string) error {
	row, err := s.store.Find(ctx, id)
	if here := programHere(); err != nil || here == "" || !isUp(row) || !waitsUnseen(row) || launchOf(row).Program == here {
		return err
	}
	return s.respawn(ctx, row)
}

// dispatch is what a new background session begins with.
type dispatch struct {
	opts   cliOptions
	limits fleet.Limits
	name   string
	prompt string
	images []llm.Image
}

// start makes a session for d and starts it. Nothing is left when it fails.
func (s *supervisor) start(ctx context.Context, d dispatch) (fleet.Session, error) {
	d.opts.HomeDir = s.home
	a, err := newApp(d.opts)
	if err != nil {
		return fleet.Session{}, err
	}
	defer func() { _ = a.Close() }()
	if config.NeedsOnboarding(s.home, a.Config) {
		return fleet.Session{}, errors.New("kode is not set up yet: run kode init")
	}
	if err := a.LLMRouter.SetSpendCap(d.limits.CostUSD); err != nil {
		return fleet.Session{}, err
	}
	if err := s.trust(ctx, a); err != nil {
		return fleet.Session{}, err
	}
	row, err := s.newRow(ctx, a, d.opts)
	if err != nil {
		return row, err
	}
	row.SessionID, row.Limits = memory.NewUUIDv7(), d.limits
	// The list and its JSON are no place for a key that was pasted by mistake.
	clean := a.scrubber()
	said := clean.Clean(d.prompt)
	row.Prompt, row.Name = memory.SessionName(said), cmp.Or(clean.Clean(d.name), s.nameFor(ctx, said, row.ID))
	row.State, row.Summary = fleet.Queued, "starts"
	if a.checkGitRepository() != nil || a.Config.Agents.WorksInPlace(a.Workspace.WorktreeRoot, a.Workspace.UserHomeDir) {
		row.CWD = row.Origin
	} else if _, err := a.runGit(ctx, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"); err != nil {
		return row, errors.New("this repository has no commit that a copy could start from: commit first, or list the repository in agents.in_place")
	}
	return row, s.add(ctx, row, &fleet.Message{Text: d.prompt, Images: d.images})
}

// add puts row into the registry and starts it.
func (s *supervisor) add(ctx context.Context, row fleet.Session, first *fleet.Message) error {
	if err := s.store.Create(ctx, row, first); err != nil {
		return err
	}
	if err := s.launch(ctx, row); err != nil {
		return errors.Join(err, s.store.Remove(context.WithoutCancel(ctx), row.ID))
	}
	return nil
}

// autoUnseen is what the user agrees to with auto mode in the background.
const autoUnseen = "It approves its own edits and every command that the sandbox can contain, also while nobody looks."

// newRow is a session that works for a with what a was started with.
func (s *supervisor) newRow(ctx context.Context, a *app, opts cliOptions) (fleet.Session, error) {
	mode := a.Authorizer.Mode()
	// The user names auto mode for this session, or is asked: a default that suits
	// a session in front of them is not enough.
	if mode.GoesAlone() && opts.PermissionMode != string(mode) {
		confirm, name, does := s.confirm, "auto", autoUnseen
		if mode == agent.ModeBypass {
			confirm, name, does = s.confirmRisk, modeName(string(mode)), "It runs everything with all your rights, also what deletes, and no person and no model looks at it first."
		}
		if confirm == nil {
			return fleet.Session{}, fmt.Errorf("%s mode runs commands without asking, and nobody watches a background session: name it with --permission-mode %s, or pick another mode", name, mode)
		}
		ok, err := confirm(ctx, strings.ToUpper(name[:1])+name[1:]+" mode in the background", "Let this session work without asking you?", s.withNo(does)...)
		if err != nil {
			return fleet.Session{}, err
		}
		if !ok {
			return fleet.Session{}, notConfirmedError(name)
		}
	}
	main := a.LLMRouter.Chosen()
	launch, err := json.Marshal(launchSettings{
		Remote: opts.Remote, Arrives: opts.Arrives,
		AddDirs: opts.AddDirs, Allow: opts.Allow, AllowedTools: opts.AllowedTools, DisallowedTools: opts.DisallowedTools,
		SystemPrompt: opts.SystemPrompt, AppendSystemPrompt: opts.AppendSystemPrompt, Mode: mode,
	})
	if err != nil {
		return fleet.Session{}, err
	}
	id := make([]byte, 3)
	_, _ = rand.Read(id) // never fails
	return fleet.Session{
		ID: hex.EncodeToString(id), Origin: a.Workspace.CWD, Launch: launch,
		Provider: main.Provider, Model: main.Model, Effort: main.ReasoningEffort,
		Mode: string(mode), Unwatched: mode.GoesAlone(),
	}, nil
}

// steeredByFiles is why it matters who wrote the files of a folder.
const steeredByFiles = "Files there can hold instructions, and kode may follow them as if they were yours."

// withNo is what a question about a mode says, with what a no does where that is not plain.
func (s *supervisor) withNo(says ...string) []string {
	if s.goesOn {
		says = append(says, "No leaves the session in this terminal, as it was; shift+tab picks another mode there.")
	}
	return says
}

// trust makes sure that the user lets background sessions work in the workspace
// of a.
func (s *supervisor) trust(ctx context.Context, a *app) error {
	trusted, err := config.IsWorkspaceTrusted(a.Workspace)
	if err != nil || trusted {
		return err
	}
	if s.confirm == nil {
		return notTrustedError{}
	}
	folder := ui.ShortenPath(a.Workspace.ProjectRoot, a.Workspace.UserHomeDir, 0)
	title, says := "Background sessions in "+folder, []string{"kode works there while you are away. " + steeredByFiles + " Whether a session asks before edits and commands is for its permission mode to say."}
	if s.goesOn {
		title = "kode goes on in " + folder + " while you are away"
		says = []string{steeredByFiles + " As before, it " + modeView(a.Authorizer.Mode(), a.Authorizer).does + ".", "Yes is kept for this folder. No leaves the session in this terminal, as it was."}
	}
	ok, err := s.confirm(ctx, title, "Do you trust the files in this folder?", says...)
	if err != nil {
		return err
	}
	if !ok {
		return notTrustedError{refused: true}
	}
	return config.SaveWorkspaceTrust(a.Workspace)
}

// fillerWords say nothing about a task when they begin its prompt.
var fillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "please": true, "can": true, "could": true, "would": true, "you": true, "i": true, "we": true,
	"want": true, "need": true, "to": true, "let's": true, "lets": true, "us": true, "me": true, "should": true, "kindly": true,
}

// taskIn is what line wants done: a command that is given a task is not named after itself and its
// options.
func taskIn(line string) string {
	task := ""
	switch name, args, _ := slash.ParseSlash(line); name {
	case "goal":
		if g, err := parseGoal(args); err == nil {
			task = g.goal
		}
	case "swarm":
		_, task, _ = parseTeamLimits(args, team.Limits{})
	case "teamwork":
		task = args
	case "loop":
		_, _, task = slash.SplitLoop(args)
	}
	return cmp.Or(strings.TrimSpace(task), line)
}

// nameFromPrompt names a session after its first message: the words with which
// it says something.
func nameFromPrompt(prompt string) string {
	line, _, _ := strings.Cut(taskIn(strings.TrimSpace(prompt)), "\n")
	words := strings.Fields(line)
	for len(words) > 1 && fillerWords[strings.ToLower(strings.Trim(words[0], ",.:;!?"))] {
		words = words[1:]
	}
	return cmp.Or(firstWords(words, maxNameRunes), "session")
}

// firstWords is as many of words as have room in most characters, and a part of the first one if that
// is too long alone.
func firstWords(words []string, most int) (text string) {
	for _, w := range words {
		next := strings.TrimSpace(text + " " + w)
		if utf8.RuneCountInString(next) > most {
			break
		}
		text = next
	}
	if text == "" && len(words) > 0 {
		text = string([]rune(words[0])[:most])
	}
	return strings.TrimRight(text, ",.:;!?")
}

// nameFor is nameFromPrompt for a new session on the list. When another one there is called so, the
// time at which it begins tells them apart, or its id when they begin at once.
func (s *supervisor) nameFor(ctx context.Context, prompt, id string) string {
	name := nameFromPrompt(prompt)
	rows, err := s.store.List(ctx)
	if err != nil {
		return name // creating it says what is wrong
	}
	for _, more := range []string{"", " · " + time.Now().Format("15:04")} {
		if !slices.ContainsFunc(rows, func(row fleet.Session) bool { return strings.EqualFold(row.Name, name+more) }) {
			return name + more
		}
	}
	return name + " · " + id
}

func toFleetLimits(l config.AgentLimits) fleet.Limits {
	return fleet.Limits{Steps: l.Steps, InputTokens: l.InputTokens, OutputTokens: l.OutputTokens, CostUSD: l.CostUSD, Time: l.Time.Std()}
}

func toConfigLimits(l fleet.Limits) config.AgentLimits {
	return config.AgentLimits{Steps: l.Steps, InputTokens: l.InputTokens, OutputTokens: l.OutputTokens, CostUSD: l.CostUSD, Time: config.Duration(l.Time)}
}

func limitsText(l fleet.Limits) string {
	var parts []string
	if l.Steps > 0 {
		parts = append(parts, fmt.Sprintf("%d steps a turn", l.Steps))
	}
	if l.Time > 0 {
		parts = append(parts, l.Time.String()+" a turn")
	}
	if l.InputTokens > 0 {
		parts = append(parts, ui.FormatInt(l.InputTokens)+" input tokens")
	}
	if l.OutputTokens > 0 {
		parts = append(parts, ui.FormatInt(l.OutputTokens)+" output tokens")
	}
	if l.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("$%g", l.CostUSD))
	}
	return cmp.Or(strings.Join(parts, " · "), "none")
}
