package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fleetOptions are the flags about background sessions.
type fleetOptions struct {
	command string // agents, attach, logs, stop, respawn, rm or __session
	target  string // the session it is about
	json    bool
	all     bool

	start  bool // --bg
	name   string
	limits config.AgentLimits // those that are given
	given  map[string]bool
}

var fleetCommands = []string{"attach", "logs", "stop", "respawn", "rm", sessionCommand}

// nearlyCommands are words that people type for a command. Alone they are no prompt,
// which a model would be paid to answer.
var nearlyCommands = map[string]string{
	"agent": "agents", "session": "agents", "sessions": "agents", "ps": "agents", "list": "agents", "log": "logs <id>", "kill": "stop <id>",
	"setup": "init", "config": "init", "login": "init", "help": "--help", "version": "--version",
}

// parseFleetCommand reads the commands about background sessions. ok is false for
// any other command line.
func parseFleetCommand(args []string) (opts cliOptions, ok bool, err error) {
	if len(args) == 0 {
		return opts, false, nil
	}
	if meant, near := nearlyCommands[args[0]]; near && len(args) == 1 {
		return opts, true, fmt.Errorf("there is no kode %s; did you mean kode %s?", args[0], meant)
	}
	opts.Fleet.command = args[0]
	if slices.Contains(fleetCommands, args[0]) {
		if args[0] == "attach" && len(args) == 1 {
			return opts, true, nil // the one that can be meant, see onlyOne
		}
		if len(args) != 2 || strings.HasPrefix(args[1], "-") {
			return opts, true, fmt.Errorf("usage: kode %s <id or name>; a prompt that begins with this word needs quotes: kode \"%s ...\"", args[0], args[0])
		}
		opts.Fleet.target = args[1]
		return opts, true, nil
	}
	if args[0] != "agents" {
		return opts, false, nil
	}
	fs := flag.NewFlagSet("kode agents", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addSessionFlags(fs, &opts)
	fs.BoolVar(&opts.Fleet.json, "json", false, "print the sessions as JSON")
	fs.BoolVar(&opts.Fleet.all, "all", false, "with --json, also those that are done")
	if err := fs.Parse(args[1:]); err != nil {
		return opts, true, flagError(fs, err)
	}
	if fs.NArg() > 0 {
		return opts, true, errors.New("usage: kode agents [--cwd <dir>] [--json] [--all]; kode --bg \"<prompt>\" starts a session")
	}
	if opts.Fleet.all && !opts.Fleet.json {
		return opts, true, errors.New("--all needs --json; the view shows every session")
	}
	return opts, true, checkMode(opts.PermissionMode)
}

// opensAgents reports whether kode without arguments opens the agent view, which
// the user has to want.
func opensAgents(stdin io.Reader, stdout io.Writer) bool {
	home, err := config.DefaultHomeDir()
	if err != nil || !ui.NewOSTerminal(stdin, stdout).IsTerminal() || !isTerminalWriter(stdout) {
		return false
	}
	cfg, err := config.UserAgents(home)
	return err == nil && cfg.OpenByDefault // an ordinary start says what is wrong with the config
}

// addSessionFlags adds the flags of a session that kode agents takes too, for the
// sessions that are started in it.
func addSessionFlags(fs *flag.FlagSet, opts *cliOptions) {
	fs.StringVar(&opts.ModelOverride, "model", "", "override main model name for this session")
	fs.StringVar(&opts.CWD, "cwd", "", "override working directory")
	fs.StringVar(&opts.PermissionMode, "permission-mode", "", "start in default, acceptEdits, auto, plan or bypassPermissions mode")
	fs.BoolFunc("dangerously-skip-permissions", "the same as --permission-mode bypassPermissions", func(value string) error {
		if yes, err := strconv.ParseBool(value); err != nil || !yes {
			return err
		}
		opts.PermissionMode = string(agent.ModeBypass)
		return nil
	})
}

func checkMode(mode string) error {
	if mode == "" || slices.Contains(config.PermissionModes, mode) {
		return nil
	}
	return fmt.Errorf("--permission-mode %q: want one of %s", mode, strings.Join(config.PermissionModes, ", "))
}

// addBackgroundFlags adds --bg and what goes with it.
func addBackgroundFlags(fs *flag.FlagSet, o *fleetOptions) {
	fs.BoolVar(&o.start, "bg", false, "start a background session with the prompt")
	fs.BoolVar(&o.start, "background", false, "start a background session with the prompt")
	fs.StringVar(&o.name, "name", "", "name of the background session")
	o.given = map[string]bool{}
	for name, limit := range map[string]string{"max-input-tokens": "input", "max-output-tokens": "output", "max-time": "time"} {
		fs.Func(name, "limit of a background session", func(v string) error {
			o.given[name] = true
			return o.limits.Set(limit + "=" + v)
		})
	}
}

// parseAroundPrompt reads the flags before and after the words of the prompt, and
// returns those. What follows "--" is all prompt.
func parseAroundPrompt(fs *flag.FlagSet, args []string) (words []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, flagError(fs, err)
		}
		rest := fs.Args()
		if end := len(args) - len(rest) - 1; len(rest) == 0 || end >= 0 && args[end] == "--" {
			return append(words, rest...), nil
		}
		words, args = append(words, rest[0]), rest[1:]
	}
}

// check refuses what makes no sense next to --bg, before anything is made.
func (o fleetOptions) check(opts cliOptions, printGiven bool) error {
	if !o.start {
		if o.name != "" || len(o.given) > 0 {
			return errors.New("--name, --max-input-tokens, --max-output-tokens and --max-time need --bg")
		}
		return nil
	}
	switch {
	case printGiven:
		return errors.New("--bg cannot be combined with -p/--print")
	case opts.RunInit, opts.ResumeSession != "":
		return errors.New("--bg starts a new session; to move one there, open it and type /bg")
	case strings.TrimSpace(opts.InitialPrompt) == "":
		return errors.New("--bg needs a prompt: kode --bg \"fix the login test\"")
	}
	return nil
}

// runFleet runs a command about background sessions.
func runFleet(ctx context.Context, opts cliOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	home, err := config.DefaultHomeDir()
	if err != nil {
		return err
	}
	s := newSupervisor(home)
	defer s.Close()
	f := opts.Fleet
	if f.start && opts.AllowedToolsDeprecated && stderr != nil {
		_, _ = fmt.Fprintln(stderr, allowedToolsNotice)
	}
	switch {
	case f.start:
		return s.startFromShell(ctx, opts, stdin, stdout)
	case f.command == "agents" && f.json:
		return s.printJSON(ctx, opts, stdout)
	case f.command == "agents":
		return s.view(ctx, opts, opts.CWD, afterwards{}, stdin, stdout)
	case f.command == sessionCommand:
		return runBackgroundSession(ctx, home, f.target, opts.SecretEnv, stderr)
	}
	var row fleet.Session
	if f.target == "" {
		var ok bool
		if row, ok, err = s.onlyOne(ctx); err == nil && !ok {
			return s.view(ctx, opts, "", afterwards{}, stdin, stdout)
		}
	} else {
		row, err = s.store.Find(ctx, f.target)
	}
	if err != nil {
		return err
	}
	said := ""
	switch f.command {
	case "attach":
		t := newAttacher(stdin, stdout)
		said, err = t.attach(ctx, s, row.ID)
		said = t.inRows(said)
	case "logs":
		return s.printLogs(ctx, row, stdout)
	case "stop":
		said, err = s.stop(ctx, row)
	case "respawn":
		said, err = "started "+row.Name+" again", s.respawn(ctx, row)
	case "rm":
		said, err = s.remove(ctx, row)
	}
	if err != nil {
		return err
	}
	if said != "" {
		_, err = io.WriteString(stdout, termSafe(said)+"\n")
	}
	return err
}

// onlyOne is the session that kode attach means when it names none: the only one of this folder that
// goes on, or the only one of it at all. Without any here it may be one of another folder. ok is
// false when it can be several.
func (s *supervisor) onlyOne(ctx context.Context) (row fleet.Session, ok bool, err error) {
	rows, err := s.startedIn(ctx, ".")
	if err == nil && len(rows) == 0 {
		rows, err = s.store.List(ctx)
	}
	if err != nil {
		return row, false, err
	}
	if len(rows) == 0 {
		return row, false, errors.New("there is no session in the background: /bg in a session moves it there, and kode --bg \"<prompt>\" starts one")
	}
	goOn := slices.DeleteFunc(slices.Clone(rows), func(row fleet.Session) bool { return processState(row) != "alive" || openElsewhere(row) })
	for _, some := range [][]fleet.Session{goOn, rows} {
		if len(some) == 1 {
			return some[0], true, nil
		}
	}
	return row, false, nil
}

// viewAfterwards opens the view for a session that was just moved to the
// background.
func viewAfterwards(ctx context.Context, opts cliOptions, stdin io.Reader, stdout io.Writer) error {
	home, err := config.DefaultHomeDir()
	if err != nil {
		return err
	}
	s := newSupervisor(home)
	defer s.Close()
	// It shows every session, and starts new ones where the user was.
	return s.view(ctx, cliOptions{CWD: opts.CWD, ModelOverride: opts.ModelOverride}, "", *opts.after, stdin, stdout)
}

// startFromShell is kode --bg.
func (s *supervisor) startFromShell(ctx context.Context, opts cliOptions, stdin io.Reader, stdout io.Writer) error {
	tty := ui.NewOSTerminal(stdin, stdout)
	if tty.IsTerminal() && isTerminalWriter(stdout) {
		p := ui.NewPrompter(ui.PrompterOptions{In: stdin, Out: stdout, Terminal: tty, Styles: ui.NewStyles(false)})
		s.confirm, s.confirmRisk = p.ConfirmStart, p.ConfirmRisk
	}
	limits, err := s.startLimits(opts)
	if err != nil {
		return err
	}
	row, err := s.start(ctx, dispatch{opts: opts, limits: limits, name: strings.TrimSpace(opts.Fleet.name), prompt: opts.InitialPrompt})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "started %s in the background: %s\n%s  kode attach %s   open it\n  kode logs %s     what it said\n  kode stop %s     end it\n  kode agents          all of them\n",
		row.ID, termSafe(row.Name), placeNote(row), row.ID, row.ID, row.ID)
	return err
}

func placeNote(row fleet.Session) string {
	if row.CWD == "" {
		return "  it works in a copy of this folder, made from the last commit\n"
	}
	return "  it works in " + termSafe(row.CWD) + " itself, without a copy: its edits and yours can collide\n"
}

// startLimits are the limits of the user's config with those of the flags over
// them.
func (s *supervisor) startLimits(opts cliOptions) (fleet.Limits, error) {
	cfg, err := config.UserAgents(s.home)
	if err != nil {
		return fleet.Limits{}, err
	}
	l, f := cfg.Limits, opts.Fleet
	if opts.MaxSteps > 0 {
		l.Steps = opts.MaxSteps
	}
	if opts.MaxBudgetUSD > 0 {
		l.CostUSD = opts.MaxBudgetUSD
	}
	if f.given["max-input-tokens"] {
		l.InputTokens = f.limits.InputTokens
	}
	if f.given["max-output-tokens"] {
		l.OutputTokens = f.limits.OutputTokens
	}
	if f.given["max-time"] {
		l.Time = f.limits.Time
	}
	return toFleetLimits(l), nil
}

// sessionJSON is a session in the output of kode agents --json, which scripts
// read: fields are added, never changed.
type sessionJSON struct {
	ID         string  `json:"id"`
	SessionID  string  `json:"sessionId"`
	Name       string  `json:"name"`
	CWD        string  `json:"cwd"`
	Worktree   *string `json:"worktree"`
	Branch     *string `json:"branch"`
	Kind       string  `json:"kind"`
	State      string  `json:"state"`
	Process    string  `json:"process"`
	WaitingFor *string `json:"waitingFor"`
	// Summary is the question it asks, the reason it waits or what it does.
	Summary        string     `json:"summary"`
	Model          string     `json:"model"`
	PermissionMode string     `json:"permissionMode"`
	Pinned         bool       `json:"pinned"`
	StartedAt      int64      `json:"startedAt"`
	UpdatedAt      int64      `json:"updatedAt"`
	StateSince     int64      `json:"stateSince"`
	Usage          usageJSON  `json:"usage"`
	Budget         budgetJSON `json:"budget"`
}

type usageJSON struct {
	Steps             int      `json:"steps"`
	InputTokens       int      `json:"inputTokens"`
	CachedInputTokens int      `json:"cachedInputTokens"`
	OutputTokens      int      `json:"outputTokens"`
	EstimatedCostUSD  *float64 `json:"estimatedCostUsd"` // null without a price
}

type budgetJSON struct {
	MaxSteps        int     `json:"maxSteps,omitempty"`
	MaxInputTokens  int     `json:"maxInputTokens,omitempty"`
	MaxOutputTokens int     `json:"maxOutputTokens,omitempty"`
	MaxCostUSD      float64 `json:"maxCostUsd,omitempty"`
	MaxSeconds      float64 `json:"maxSeconds,omitempty"`
}

func toJSON(row fleet.Session) sessionJSON {
	orNull := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	out := sessionJSON{
		ID: row.ID, SessionID: row.SessionID, Name: row.Name, CWD: cmp.Or(row.CWD, row.Origin),
		Worktree: orNull(row.Worktree), Branch: orNull(row.Branch), Kind: "background",
		State: string(row.State), Process: processState(row), WaitingFor: orNull(row.Waiting), Summary: row.Summary,
		Model: row.Provider + "/" + row.Model, PermissionMode: row.Mode, Pinned: row.Pinned,
		StartedAt: row.Created.UnixMilli(), UpdatedAt: row.Updated.UnixMilli(), StateSince: row.Since.UnixMilli(),
		Usage: usageJSON{Steps: row.Usage.Steps, InputTokens: row.Usage.InputTokens, CachedInputTokens: row.Usage.CachedInputTokens, OutputTokens: row.Usage.OutputTokens},
		Budget: budgetJSON{MaxSteps: row.Limits.Steps, MaxInputTokens: row.Limits.InputTokens, MaxOutputTokens: row.Limits.OutputTokens,
			MaxCostUSD: row.Limits.CostUSD, MaxSeconds: row.Limits.Time.Seconds()},
	}
	if row.Usage.HasCost {
		out.Usage.EstimatedCostUSD = &row.Usage.CostUSD
	}
	return out
}

func processState(row fleet.Session) string {
	if row.Alive || row.Starting(time.Now()) {
		return "alive"
	}
	return "exited"
}

// printJSON lists the sessions that work or wait, or with --all every one.
func (s *supervisor) printJSON(ctx context.Context, opts cliOptions, stdout io.Writer) error {
	rows, err := s.startedIn(ctx, opts.CWD)
	if err != nil {
		return err
	}
	out := []sessionJSON{} // [] when there are none
	for _, row := range rows {
		open := row.State == fleet.Working || row.State == fleet.NeedsInput || row.State == fleet.Queued
		if open || opts.Fleet.all {
			out = append(out, toJSON(row))
		}
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// startedIn lists the sessions that were started in dir or below it, also those that
// work in a worktree now; "" is every session.
func (s *supervisor) startedIn(ctx context.Context, dir string) ([]fleet.Session, error) {
	rows, err := s.store.List(ctx)
	if err != nil || dir == "" {
		return rows, err
	}
	ws, err := config.ResolveWorkspace(dir, s.home)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(row fleet.Session) bool {
		return !pathguard.LexicallyWithin(ws.CWD, row.Origin) && !pathguard.LexicallyWithin(ws.CWD, row.CWD)
	}), nil
}

const maxLoggedBytes = 64 << 10

// printLogs prints the end of the conversation, what happened to the session, and
// what its process said about itself.
func (s *supervisor) printLogs(ctx context.Context, row fleet.Session, stdout io.Writer) error {
	a, err := newApp(cliOptions{HomeDir: s.home, CWD: row.Origin})
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	out := ui.NewRenderer(stdout, ui.NewStyles(a.Config.NoColor || !isTerminalWriter(stdout)))
	if cwd := cmp.Or(row.CWD, row.Origin); cwd != "" {
		if hist, err := a.Sessions.History(ctx, cwd, row.SessionID); err == nil && len(hist) > 0 {
			redactMessages(hist, a.scrubber())
			out.Transcript(hist, a.toolCallLabel)
			out.BlankLine()
		}
	}
	out.Info(fmt.Sprintf("%s · %s · %s", row.Name, ui.StateWord(string(row.State)), row.Summary))
	events, err := s.store.Events(ctx, row.ID)
	if err != nil {
		return err
	}
	for _, e := range events[max(0, len(events)-20):] {
		out.Info(strings.TrimSpace(e.At.Local().Format(time.DateTime) + "  " + e.Kind + "  " + e.Detail))
	}
	raw, err := os.ReadFile(s.logPath(row.ID))
	if err != nil || len(raw) == 0 {
		return nil // it has nothing to say
	}
	raw = raw[max(0, len(raw)-maxLoggedBytes):]
	out.BlankLine()
	out.Info("its process said:")
	out.Info(textutil.TruncateUTF8(scrubSecretsOnly(strings.ToValidUTF8(string(raw), "?")), maxLoggedBytes))
	return nil
}

// attacher shows background sessions on the terminal of this process.
type attacher struct {
	editor *ui.Editor
	tty    *ui.OSTerminal
	out    io.Writer
	// quit says that the user left the last one with /quit or ctrl+d, which ends kode, and not with
	// ←, which goes back to the list.
	quit bool
}

// leftKode is what a session says to the terminal of such a user.
const leftKode = "the session goes on in the background"

func newAttacher(stdin io.Reader, stdout io.Writer) *attacher {
	tty := ui.NewOSTerminal(stdin, stdout)
	return &attacher{editor: ui.NewEditor(ui.EditorOptions{In: stdin, Out: stdout, Terminal: tty}), tty: tty, out: stdout}
}

// inRows breaks what is said after attach between words, where the terminal would break within one.
func (t *attacher) inRows(said string) string {
	cols, _, _ := t.tty.Size()
	return ui.WrapPlainWords(said, cols-1)
}

// attach opens a session until the user leaves it or it ends, and returns what to
// say then.
func (t *attacher) attach(ctx context.Context, s *supervisor, id string) (said string, err error) {
	if !t.tty.IsTerminal() || !isTerminalWriter(t.out) {
		return "", errors.New("kode attach needs a terminal")
	}
	if err := s.renew(ctx, id); err != nil {
		return "", err
	}
	row, err := s.run(ctx, id)
	if err != nil {
		return "", err
	}
	resized, stopWatching := watchResizes()
	defer stopWatching()
	screen := &ui.SessionScreen{Out: t.out}
	err = t.editor.Lend(func(read func(context.Context, []byte) (int, error)) error {
		defer screen.Leave()
		var err error
		said, err = fleet.Attach(ctx, row, fleet.Screen{
			Name: t.tty.Name(),
			Read: read, Out: screen, Resized: resized,
			Size: func() (int, int) { cols, rows, _ := t.tty.Size(); return cols, rows },
		})
		return err
	})
	t.quit = err == nil && said == leftKode
	switch {
	case errors.Is(err, fleet.ErrLost):
		return "", fmt.Errorf("the process of %s has ended; kode logs %s says more", row.Name, id)
	case err != nil:
		return "", err
	case t.quit && !launchOf(row).Remote:
		said = leftBehindAs(row, s.stateOf(ctx, row)) + " · kode attach " + id + " opens it again"
	case said == "" || t.quit:
		said = "back from " + row.Name
		if now, err := s.store.Find(ctx, row.ID); err == nil && (now.State == fleet.Working || now.State == fleet.Queued) {
			said = row.Name + " goes on in the background"
		}
		if launchOf(row).Remote {
			said = fmt.Sprintf("%s goes on in the background, and your phone still opens it\nkode attach %s opens it here, kode stop %s ends it", row.Name, id, id)
		}
	}
	return said, nil
}

func (s *supervisor) stateOf(ctx context.Context, row fleet.Session) fleet.State {
	if now, err := s.store.Find(ctx, row.ID); err == nil {
		return now.State
	}
	return row.State
}

// leftBehindAs says what a session is at that the user has just left.
func leftBehindAs(row fleet.Session, state fleet.State) string {
	switch state {
	case fleet.Working:
		return row.Name + " goes on working in the background"
	case fleet.Queued, fleet.NeedsInput:
		return row.Name + " " + standsAs(state) + ", and waits in the background"
	}
	return row.Name + " " + standsAs(state) + ", and stays on the list of kode agents"
}

// standsAs says behind the name of a session what it is at, in the words of the list.
func standsAs(state fleet.State) string {
	word := ui.StateWord(string(state))
	switch state {
	case fleet.NeedsInput:
		return word
	case fleet.Idle, fleet.Failed, fleet.Stopped:
		return "has " + word
	}
	return "is " + word
}

// countStates says how many sessions are at what, in the words of the list.
func countStates(states []fleet.State, sep string) string {
	words := make([]string, len(states))
	for i, state := range states {
		words[i] = string(state)
	}
	return ui.CountStates(words, sep)
}

// watchResizes tells when the terminal has another size, and nothing more once stop has returned.
func watchResizes() (resized <-chan os.Signal, stop func()) {
	signals := make(chan os.Signal, 1) // the one that waits stands for all behind it
	signal.Notify(signals, syscall.SIGWINCH)
	return signals, func() {
		signal.Stop(signals)
		select {
		case <-signals: // nobody took it in time
		default:
		}
	}
}
