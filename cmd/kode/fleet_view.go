package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

var errUsageMode = errors.New("usage: /mode <default|accept edits|auto|plan|bypass permissions>")

// closeToLimit is the share of a limit from which the view warns.
const closeToLimit = 0.8

var (
	errConfirmAuto   = errors.New("auto mode: the session approves its own edits and commands while nobody looks; enter again starts it")
	errConfirmBypass = errors.New("bypass permissions: the session runs everything with all your rights, and nobody looks at it; enter again starts it")
)

// fleetView is `kode agents`: the sessions of the registry in the agent view.
type fleetView struct {
	*supervisor
	app      *app
	opts     cliOptions // of the sessions that are started here
	limits   fleet.Limits
	under    string // shows only the sessions of this directory
	prompter *ui.Prompter
	term     *attacher
	prompt   string // what is being sent
	agreed   string // the prompt that may start in auto mode when it is sent again
	said     string // for the shell, once the list is closed
}

// view shows the agent view until the user leaves it, with the sessions under a
// directory or, for "", all of them. back is where it was opened from.
func (s *supervisor) view(ctx context.Context, opts cliOptions, under string, back afterwards, stdin io.Reader, stdout io.Writer) error {
	opts.HomeDir = s.home
	a, err := newApp(opts)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	tty := ui.NewOSTerminal(stdin, stdout)
	if !tty.IsTerminal() || !isTerminalWriter(stdout) {
		return errors.New("kode agents needs a terminal; kode agents --json prints the sessions")
	}
	limits, err := s.startLimits(opts)
	if err != nil {
		return err
	}
	styles := ui.NewStyles(a.Config.NoColor)
	screen := ui.NewScreen(stdout, tty, styles)
	files := codeindex.NewFileList(codeindex.FileListOptions{Workspace: a.Workspace, WorkspaceRoot: a.WorkspaceRoot})
	defer func() { _ = files.Close() }()
	viewCtx, cancelView := context.WithCancel(ctx)
	defer cancelView()
	var interrupted atomic.Bool
	editor := ui.NewEditor(ui.EditorOptions{
		In: stdin, Out: screen, Styles: styles, Terminal: tty, Screen: screen, Files: files.Entries,
		Commands: func() []ui.SlashItem { return viewCommands },
		Status:   func() (string, ui.Tone) { return "", ui.ToneNormal }, // the view says what the keys do
		OnInterrupt: func() {
			interrupted.Store(true)
			cancelView()
		},
		PasteImage: func(ctx context.Context) (llm.Image, error) {
			return readClipboardImage(ctx, a.Workspace.TmpDir)
		},
		AttachPath: func(path string) (llm.Image, bool) { return readImageFile(path, a.Workspace.UserHomeDir) },
	})
	v := &fleetView{
		supervisor: s, app: a, opts: opts, limits: limits, under: under,
		prompter: ui.NewPrompter(ui.PrompterOptions{Editor: editor, Out: screen, Styles: styles}),
		term:     &attacher{editor: editor, tty: tty, out: stdout},
	}
	s.confirm, s.confirmRisk = v.prompter.ConfirmStart, v.prompter.ConfirmRisk
	if err := s.trust(viewCtx, a); err != nil {
		return err
	}
	s.confirm, s.confirmRisk = v.confirmByEnter(errConfirmAuto), v.confirmByEnter(errConfirmBypass)
	if err := editor.SetFullscreen(viewCtx, true); err != nil {
		return err
	}
	defer func() {
		_ = editor.SetFullscreen(viewCtx, false)
		if v.said != "" {
			_, _ = io.WriteString(stdout, termSafe(v.said)+"\n")
		}
	}()
	if config.TerminalTellsItsBackground() {
		screen.AskBackground()
	}
	files.WarmAsync()

	for selected := back.session; ; {
		leftByEsc, err := v.prompter.AgentView(viewCtx, v.options(selected))
		if interrupted.Load() && ctx.Err() == nil {
			return nil
		}
		if err != nil || back.session == "" || !leftByEsc {
			return err
		}
		// The view was opened from this session, so the way out leads there.
		if _, err := v.open(viewCtx, back.session); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if row, err := s.store.Find(viewCtx, back.session); err != nil || !row.Alive {
			return err
		}
		selected = back.session
	}
}

// confirmByEnter has the user send a line a second time to agree to what it
// starts, as a dialog would hide the list. asks says what that is.
func (v *fleetView) confirmByEnter(asks error) func(context.Context, string, string, ...string) (bool, error) {
	return func(context.Context, string, string, ...string) (bool, error) {
		if v.agreed != "" && v.agreed == v.prompt {
			return true, nil
		}
		v.agreed = v.prompt // another one is not agreed to
		return false, asks
	}
}

func (v *fleetView) options(selected string) ui.AgentViewOptions {
	cfg := v.app.Config.Agents
	return ui.AgentViewOptions{
		Rows: v.rows, Next: v.next, Dispatch: v.dispatch, Command: v.command,
		Open: v.open, Reply: v.reply, Answer: v.answer,
		Stop:   v.with(v.stop),
		Remove: v.with(v.remove),
		Rename: v.rename, Pin: v.store.Pin, Swap: v.store.Swap,
		ByDir: cfg.GroupBy == config.GroupByDirectory, Bell: cfg.Bell, Selected: selected,
		SetByDir: func(byDir bool) error {
			_, err := config.SaveAgentsGroupBy(filepath.Join(v.app.Workspace.HomeDir, "config.yaml"), byDir)
			return err
		},
	}
}

// open shows a session until the user leaves it, for the list or, with io.EOF, for the shell.
func (v *fleetView) open(ctx context.Context, id string) (notice string, err error) {
	notice, err = v.term.attach(ctx, v.supervisor, id)
	if err == nil && v.term.quit {
		v.said = notice
		return "", io.EOF
	}
	return notice, err
}

// with runs do on the session as it is now.
func (v *fleetView) with(do func(context.Context, fleet.Session) (string, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, id string) (string, error) {
		row, err := v.store.Find(ctx, id)
		if err != nil {
			return "", err
		}
		return do(ctx, row)
	}
}

func (v *fleetView) rows(ctx context.Context) ([]ui.SessionRow, error) {
	list, err := v.startedIn(ctx, v.under)
	if err != nil {
		return nil, err
	}
	out := make([]ui.SessionRow, len(list))
	for i, row := range list {
		out[i] = v.row(row)
	}
	return out, nil
}

func (v *fleetView) row(row fleet.Session) ui.SessionRow {
	home := v.app.Workspace.UserHomeDir
	out := ui.SessionRow{
		ID: row.ID, Name: row.Name, State: string(row.State), Since: row.Since, Summary: row.Summary,
		Dir: ui.ShortenPath(row.Origin, home, 0), Model: row.Model, Usage: usageText(row, true),
		Pinned: row.Pinned, Running: processState(row) == "alive", Prompt: row.Prompt, Result: row.Result,
		OnlyInside: row.Waiting == fleet.WaitPermission,
	}
	if row.Question != nil {
		out.QuestionID = row.Question.ID
		for _, p := range row.Question.Parts {
			q := ui.AskQuestion{Header: p.Header, Question: p.Text, MultiSelect: p.Multi}
			for _, o := range p.Options {
				q.Options = append(q.Options, ui.AskOption{Label: o.Label, Description: o.Description})
			}
			out.Questions = append(out.Questions, q)
		}
	}
	place := "in " + out.Dir
	switch {
	case row.Worktree != "":
		place = "branch " + row.Branch + " in " + ui.ShortenPath(row.Worktree, home, 0)
	case row.CWD == "":
		place = "gets a copy of " + out.Dir
	default:
		place += " itself, without a copy"
	}
	model := row.Model
	if row.Effort != "" {
		model += " " + row.Effort
	}
	out.Facts = []string{
		row.ID + " · " + model + " · " + row.Provider + " · " + modeName(row.Mode) + " mode",
		place,
		usageText(row, false) + " · limits of the session: " + limitsText(row.Limits),
	}
	if row.AttachedBy != "" {
		out.Facts = append(out.Facts, "open in "+row.AttachedBy)
	}
	return out
}

// usageText is what a session has used, and in short form only what matters most
// at the moment: a limit that it is close to.
func usageText(row fleet.Session, short bool) string {
	u, l := row.Usage, row.Limits
	cost := ""
	if u.HasCost {
		cost = fmt.Sprintf("$%.2f", u.CostUSD)
	}
	if short {
		for _, of := range []struct {
			used, limit float64
			text        string
		}{
			{u.CostUSD, l.CostUSD, fmt.Sprintf("$%g", l.CostUSD)},
			{float64(u.InputTokens), float64(l.InputTokens), ui.FormatTokens(l.InputTokens) + " in"},
			{float64(u.OutputTokens), float64(l.OutputTokens), ui.FormatTokens(l.OutputTokens) + " out"},
		} {
			if of.limit > 0 && of.used >= closeToLimit*of.limit {
				return fmt.Sprintf("%.0f%% of %s", 100*of.used/of.limit, of.text)
			}
		}
		return cmp.Or(cost, ui.FormatTokens(u.InputTokens+u.OutputTokens))
	}
	parts := []string{
		fmt.Sprintf("%d %s", u.Steps, textutil.Plural(u.Steps, "request", "requests")),
		fmt.Sprintf("%s in (%s cached)", ui.FormatTokens(u.InputTokens), ui.FormatTokens(u.CachedInputTokens)),
		ui.FormatTokens(u.OutputTokens) + " out",
	}
	if cost != "" {
		parts = append(parts, cost)
	}
	return strings.Join(parts, " · ")
}

// next says what the next session starts with.
func (v *fleetView) next() string {
	main := v.app.LLMRouter.ModelsSnapshot().Main
	parts := []string{cmp.Or(v.opts.ModelOverride, main.Model)}
	if effort := cmp.Or(v.opts.EffortOverride, main.ReasoningEffort); effort != "" {
		parts = append(parts, effort)
	}
	parts = append(parts, modeName(cmp.Or(v.opts.PermissionMode, string(v.app.Authorizer.Mode())))+" mode")
	if l := limitsText(v.limits); l != "none" {
		parts = append(parts, l)
	}
	return strings.Join(parts, " · ")
}

func (v *fleetView) dispatch(ctx context.Context, prompt string, images []llm.Image) (id, notice string, err error) {
	v.prompt = prompt
	row, err := v.start(ctx, dispatch{opts: v.opts, limits: v.limits, prompt: prompt, images: images})
	if err != nil {
		return "", "", err
	}
	v.agreed = ""
	notice = "started " + row.Name + " in a copy of the folder"
	if row.CWD != "" {
		notice = "started " + row.Name + " in the directory itself: without a copy its edits and yours can collide"
	}
	if n := v.working(ctx); n >= v.app.Config.Agents.MaxRunning {
		notice += fmt.Sprintf("; it waits, as %d work already", n)
	} else if n > 1 {
		notice += fmt.Sprintf(" · %d sessions share your quota", n)
	}
	return row.ID, notice, nil
}

// working counts the sessions that have a slot now.
func (v *fleetView) working(ctx context.Context) (n int) {
	rows, err := v.store.List(ctx)
	if err != nil {
		return 0
	}
	for _, row := range rows {
		if row.State == fleet.Working {
			n++
		}
	}
	return n
}

func (v *fleetView) reply(ctx context.Context, id, text string) (string, error) {
	row, err := v.store.Find(ctx, id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "/stop" {
		return v.stop(ctx, row)
	}
	if err := refuseTerminalCommand(text, "in the open session: enter opens it"); err != nil {
		return "", err
	}
	if err := v.send(ctx, row, fleet.Message{Text: text}); err != nil {
		return "", err
	}
	if row.State == fleet.Working || row.State == fleet.Queued {
		return "sent; " + row.Name + " reads it after this step", nil
	}
	if row.Waiting == fleet.WaitPermission { // which a message does not answer
		return "sent; " + row.Name + " reads it once you have answered: enter opens it", nil
	}
	return "sent to " + row.Name, nil
}

func (v *fleetView) answer(ctx context.Context, id, questionID string, answers []ui.AskAnswer) (string, error) {
	row, err := v.store.Find(ctx, id)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(answers)
	if err != nil {
		return "", err
	}
	if err := v.send(ctx, row, fleet.Message{Text: string(raw), QuestionID: questionID}); err != nil {
		return "", err
	}
	if _, err := v.awaitArrival(ctx, id, questionID, v.patience); err != nil {
		return "", err
	}
	return "answered " + row.Name, nil
}

func (v *fleetView) rename(ctx context.Context, id, name string) error {
	name, err := memory.NewSessionName(name)
	if err != nil {
		return err
	}
	return v.store.Rename(ctx, id, name)
}

// viewCommands are those of the view itself. Any other line that begins with a
// slash is for a new session, as far as one can do something with it.
var viewCommands = []ui.SlashItem{
	{Name: "effort", ArgHint: "<level>", Description: "reasoning effort of new sessions"},
	{Name: "exit", Description: "leave; the sessions go on"},
	{Name: "limits", ArgHint: "[steps=n|input=n|output=n|cost=$|time=30m]", Description: "how much a new session may use"},
	{Name: "mode", ArgHint: "<default|acceptEdits|auto|plan>", Description: "permission mode of new sessions"},
	{Name: "model", ArgHint: "[name]", Description: "model of new sessions"},
	{Name: "resume", Description: "bring an earlier conversation of this directory here"},
}

func (v *fleetView) command(ctx context.Context, line string) (notice string, handled, quit bool, err error) {
	name, args, _ := slash.ParseSlash(line)
	v.prompt = line
	switch name {
	case "exit", "quit":
		return "", true, true, nil
	case "model":
		notice, err = v.pickModel(ctx, args)
	case "effort":
		level := strings.ToLower(args)
		if !slices.Contains(config.ReasoningEfforts, level) {
			return "", true, false, errors.New("usage: /effort <level>, one of " + strings.Join(config.ReasoningEfforts, ", "))
		}
		v.opts.EffortOverride = level
		notice = "new sessions use effort " + level
	case "mode":
		if args == "" {
			return "", true, false, errUsageMode
		}
		mode := strings.ReplaceAll(args, " ", "") // on the screen it is "accept edits"
		if i := slices.IndexFunc(config.PermissionModes, func(m string) bool { return strings.EqualFold(m, mode) }); i >= 0 {
			mode = config.PermissionModes[i]
		}
		if checkMode(mode) != nil {
			return "", true, false, errUsageMode
		}
		v.opts.PermissionMode, v.agreed = mode, ""
		notice = "new sessions start in " + modeName(mode) + " mode"
	case "limits":
		l := toConfigLimits(v.limits)
		for _, arg := range strings.Fields(args) {
			if err := l.Set(arg); err != nil {
				return "", true, false, err
			}
		}
		v.limits = toFleetLimits(l)
		notice = "limits of new sessions: " + limitsText(v.limits)
	case "resume":
		if notice, err = v.bringBack(ctx); err == nil {
			v.agreed = ""
		}
	default:
		if slash.IsLocal(line) {
			return "", true, false, errors.New("/" + name + " is no task for a new session; this list has /effort, /exit, /limits, /mode, /model and /resume")
		}
		return "", false, false, nil
	}
	return notice, true, false, err
}

func (v *fleetView) pickModel(ctx context.Context, name string) (string, error) {
	if name == "" {
		models := v.app.LLMRouter.ModelsSnapshot()
		var items []ui.PickItem
		for _, c := range models.Choices {
			items = append(items, ui.PickItem{Label: c.Model, Detail: c.Provider, Current: c.Model == cmp.Or(v.opts.ModelOverride, models.Main.Model)})
		}
		if len(items) == 0 {
			return "", errors.New("/model <name>; models.choices in ~/.kode/config.yaml lists none to pick from")
		}
		i, ok, err := v.prompter.Pick(ctx, "Model of new sessions", items)
		if err != nil || !ok {
			return "", ignoreInterrupt(err)
		}
		name = items[i].Label
	}
	v.opts.ModelOverride, v.opts.EffortOverride = name, ""
	return "new sessions use " + name, nil
}

// bringBack puts an earlier conversation on the list, where it can be opened and
// replied to.
func (v *fleetView) bringBack(ctx context.Context) (string, error) {
	saved, err := v.app.Sessions.ListByCWD(ctx, v.app.Workspace.CWD, 50)
	if err != nil {
		return "", err
	}
	var items []ui.PickItem
	var found []memory.SessionSummary
	for _, sum := range saved {
		if _, listed, err := v.store.OfTranscript(ctx, sum.ID); err != nil {
			return "", err
		} else if !listed {
			found = append(found, sum)
			items = append(items, ui.PickItem{Label: ui.TypedText(sum.Title), Detail: ago(sum.UpdatedAt, time.Now())})
		}
	}
	if len(items) == 0 {
		return "no other conversation was saved in this directory", nil
	}
	i, ok, err := v.prompter.Pick(ctx, "Bring a conversation back", items)
	if err != nil || !ok {
		return "", ignoreInterrupt(err)
	}
	return v.bring(ctx, found[i])
}

// bring puts a saved conversation on the list.
func (v *fleetView) bring(ctx context.Context, sum memory.SessionSummary) (string, error) {
	if config.IsLocked(v.app.openMark(sum.ID)) {
		return "", errors.New("that conversation is open in another terminal: /bg there brings it here")
	}
	row, err := v.newRow(ctx, v.app, v.opts)
	if err != nil {
		return "", err
	}
	title := v.app.scrubber().Clean(ui.TypedText(sum.Title))
	row.SessionID, row.Name, row.Prompt = sum.ID, cmp.Or(sum.Name, v.nameFor(ctx, title, row.ID)), title
	row.CWD, row.State, row.Limits = row.Origin, fleet.Idle, v.limits
	row.Summary = "an earlier conversation; reply to go on with it"
	row.Usage = fleet.Usage{InputTokens: sum.Usage.InputTokens, CachedInputTokens: sum.Usage.CachedInputTokens, OutputTokens: sum.Usage.OutputTokens}
	return row.Name + " is on the list now", v.store.Create(ctx, row, nil)
}
