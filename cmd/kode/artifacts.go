package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// planReviewer answers plan_submit through the terminal: the full-screen
// viewer in fullscreen, the printed plan and a dialog in classic.
type planReviewer struct {
	prompter *ui.Prompter
	store    *artifact.Store
	notify   func(context.Context, string)
	teamwork func() *teamworkUI // takes the plans that are specifications
}

func (r planReviewer) CanAnswer() bool { return r.prompter.CanAnswer() }

func (r planReviewer) ReviewPlan(ctx context.Context, m artifact.Meta) (artifact.Decision, error) {
	ask := func(approving string) (artifact.Decision, error) { return r.ask(ctx, m, approving) }
	if r.teamwork == nil {
		return ask("")
	}
	text, err := r.store.Content(m.ID)
	if err != nil {
		return artifact.Decision{}, err
	}
	if dec, ok, err := r.teamwork().reviewSpec(m.Name, text, ask); ok {
		return dec, err
	}
	return ask("")
}

// approvedPlan is a plan whose approval does more than usual.
type approvedPlan struct {
	ui.ArtifactSource
	approving string
}

func (p approvedPlan) Info() (ui.ArtifactInfo, error) {
	info, err := p.ArtifactSource.Info()
	info.Approving = p.approving
	return info, err
}

func (r planReviewer) ask(ctx context.Context, m artifact.Meta, approving string) (artifact.Decision, error) {
	if r.notify != nil {
		r.notify(ctx, "plan_submit requires approval: "+m.Name)
	}
	dec, err := r.prompter.ViewArtifact(ctx, approvedPlan{r.store.Source(m.ID), approving}, true)
	if err != nil {
		return artifact.Decision{}, err
	}
	switch dec.Action {
	case ui.ArtifactApprove:
		return artifact.Decision{Outcome: artifact.OutcomeApproved, Mode: agent.Mode(dec.Mode)}, nil
	case ui.ArtifactUnanswered:
		return artifact.Decision{Outcome: artifact.OutcomeApproved, Mode: agent.ModeAuto, Unasked: true}, nil
	case ui.ArtifactReject:
		return artifact.Decision{Outcome: artifact.OutcomeRejected, Reason: dec.Reason}, nil
	case ui.ArtifactRequestChanges:
		return artifact.Decision{Outcome: artifact.OutcomeChangesRequested}, nil
	}
	return artifact.Decision{}, ui.ErrInputInterrupted
}

// terminalRunner runs a program attached to the terminal (the user's
// editor); tests replace it.
type terminalRunner func(ctx context.Context, spec procgroup.Spec) (int, error)

func runOnTerminal(ctx context.Context, spec procgroup.Spec) (int, error) {
	return procgroup.RunAttached(ctx, spec, os.Stdin, os.Stdout, os.Stderr)
}

// artifactUI runs /artifacts and hands the user's comments and offline
// decisions to the agent with the next message.
type artifactUI struct {
	app      *app
	store    *artifact.Store
	prompter *ui.Prompter
	renderer *ui.Renderer
	session  *agent.Session
	active   *activeSession
	now      func() time.Time
	// runTerminal runs the editor; openFile opens media in the system viewer.
	runTerminal terminalRunner
	openFile    func(ctx context.Context, path string) error
	// editor is the editor command; nil reads $VISUAL / $EDITOR.
	editor []string
	// next is the message that the REPL sends once the command is over, "" for none.
	next *string
	// held keeps a decision until the turn is over, beside which this looks at the artifacts. nil is
	// for one between two turns.
	held  func(do func(ctx context.Context) (string, error)) string
	after *artifactUI // who does it then
}

// beside is u for a command beside a turn: what the user decides there goes to u once that is over.
func (u *artifactUI) beside(held func(do func(ctx context.Context) (string, error)) string) *artifactUI {
	other := *u
	other.next, other.held, other.after = new(string), held, u
	return &other
}

// command is /artifacts [name].
func (u *artifactUI) command(ctx context.Context, name string) (string, error) {
	if u.held == nil && slash.IsBeside(ctx) {
		return u.beside(u.app.held).command(ctx, name)
	}
	if name != "" {
		m, err := u.find(ctx, name)
		if err != nil {
			return "", err
		}
		note, err := u.open(ctx, m)
		if err != nil || note != "" {
			return note, err
		}
		return u.unsent(ctx), nil
	}
	list, err := u.store.List(ctx)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "no artifacts yet: kode saves plans and reports here (in plan mode it writes its plan as one)", nil
	}
	if !u.prompter.CanAnswer() {
		return u.plainList(list), nil
	}
	return u.listAtTerminal(ctx)
}

// listAtTerminal shows the list at the terminal until the user leaves it,
// applying the actions they pick, and joins the notes the actions left for
// the agent.
func (u *artifactUI) listAtTerminal(ctx context.Context) (string, error) {
	s := &artifactListSession{u: u}
	for {
		done, err := s.round(ctx)
		if err != nil {
			return "", err
		}
		if done {
			if s.left {
				s.add(u.unsent(ctx))
			}
			return strings.Join(s.notes, "\n"), nil
		}
	}
}

// artifactListSession is the /artifacts list as the terminal shows it: the
// artifacts last read, their rows, the row the cursor goes back to, and the
// notes the actions left for the agent.
type artifactListSession struct {
	u      *artifactUI
	cursor int
	list   []artifact.Meta
	rows   []ui.ArtifactRow
	notes  []string
	left   bool // an artifact was opened and closed without a decision
}

func (s *artifactListSession) add(note string) {
	if note != "" {
		s.notes = append(s.notes, note)
	}
}

// round shows the list as the store has it now and applies the action the
// user picks on it; done says the user left the list, or sent kode to work.
func (s *artifactListSession) round(ctx context.Context) (bool, error) {
	list, err := s.u.store.List(ctx)
	if err != nil {
		return false, err
	}
	s.list, s.rows = list, s.u.artifactRows(list)
	idx, act, ok, err := s.u.prompter.ArtifactList(ctx, s.options())
	if errors.Is(err, ui.ErrInputInterrupted) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	s.cursor = idx
	note, err := s.u.runAction(ctx, s.list[idx], act)
	if err != nil {
		return false, err
	}
	s.add(note)
	s.left = s.left || act == ui.ArtifactOpen && note == ""
	return *s.u.next != "", nil
}

// options is the list the dialog shows: the rows of the artifacts last read,
// with the preview and the editor hooked to those artifacts.
func (s *artifactListSession) options() ui.ArtifactListOptions {
	return ui.ArtifactListOptions{
		Rows:    s.rows,
		Cursor:  s.cursor,
		Preview: func(i int) (string, error) { return s.u.preview(s.list[i]) },
		Editor:  s.edit,
	}
}

// edit opens row i in the user's editor, and refreshes the artifact and its
// row, so the list still on screen shows the revision the edit saved.
func (s *artifactListSession) edit(ctx context.Context, i int) (string, error) {
	note, err := s.u.edit(ctx, s.list[i])
	if m, gerr := s.u.store.Get(s.list[i].ID); gerr == nil {
		s.list[i], s.rows[i].Detail = m, s.u.detail(m)
	}
	return note, err
}

// artifactRows is the list row of every artifact, with its detail line.
func (u *artifactUI) artifactRows(list []artifact.Meta) []ui.ArtifactRow {
	rows := make([]ui.ArtifactRow, len(list))
	for i, m := range list {
		rows[i] = ui.ArtifactRow{Name: m.Name, Kind: string(m.Kind), Detail: u.detail(m)}
	}
	return rows
}

// runAction does what the user picked for m in the list: it opens it, or
// asks for the mode or the reason that approves or rejects a plan, and
// returns the note the action left for the agent.
func (u *artifactUI) runAction(ctx context.Context, m artifact.Meta, act ui.ArtifactListAction) (string, error) {
	switch act {
	case ui.ArtifactOpen:
		return u.open(ctx, m)
	case ui.ArtifactListApprove:
		mode, chosen, err := u.prompter.ChoosePlanMode(ctx, ui.TermSafe(m.Name))
		if err != nil || !chosen {
			return "", err
		}
		return u.apply(ctx, m, ui.ArtifactDecision{Action: ui.ArtifactApprove, Mode: mode})
	case ui.ArtifactListReject:
		reason, chosen, err := u.prompter.AskLine(ctx, "Why reject "+ui.TermSafe(m.Name)+"? (sent to kode)", "")
		if err != nil || !chosen {
			return "", err
		}
		return u.apply(ctx, m, ui.ArtifactDecision{Action: ui.ArtifactReject, Reason: reason})
	}
	return "", nil
}

// find matches name exactly, then as the only artifact whose name starts
// with it (ignoring case).
func (u *artifactUI) find(ctx context.Context, name string) (artifact.Meta, error) {
	if m, err := u.store.Find(ctx, name); err == nil {
		return m, nil
	}
	list, err := u.store.List(ctx)
	if err != nil {
		return artifact.Meta{}, err
	}
	var hits []artifact.Meta
	for _, m := range list {
		if strings.HasPrefix(strings.ToLower(m.Name), strings.ToLower(name)) {
			hits = append(hits, m)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	if len(hits) > 1 {
		return artifact.Meta{}, fmt.Errorf("%d artifacts start with %q; /artifacts lists them", len(hits), ui.TermSafe(name))
	}
	return artifact.Meta{}, fmt.Errorf("no artifact named %q (/artifacts lists them)", ui.TermSafe(name))
}

// open shows m: the viewer for a plan or document, the image or the system
// viewer for media.
func (u *artifactUI) open(ctx context.Context, m artifact.Meta) (string, error) {
	if m.Kind == artifact.KindMedia {
		return u.openMedia(ctx, m)
	}
	if !u.prompter.CanAnswer() {
		text, err := u.store.Content(m.ID)
		if err != nil {
			return "", err
		}
		return ui.TermSafe(text), nil
	}
	dec, err := u.prompter.ViewArtifact(ctx, u.store.Source(m.ID), false)
	if err != nil {
		return "", err
	}
	return u.apply(ctx, m, dec)
}

// unsent says, once the viewer is closed, how many comments wait for the next message,
// unless they are being sent.
func (u *artifactUI) unsent(ctx context.Context) string {
	pending, err := u.store.Undelivered(ctx)
	if err != nil || *u.next != "" {
		return "" // the next message says why it does not have them
	}
	n := 0
	for _, p := range pending {
		n += len(p.Comments)
	}
	return waitingComments(n)
}

// waitingComments is the line that says when kode gets n comments, "" for none.
func waitingComments(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d %s for kode with your next message", n, textutil.Plural(n, "comment", "comments"))
}

// apply records a decision made in /artifacts, outside plan_submit: the
// status, the mode for an approval, and a note the agent reads with the
// next message. Comments that are sent, and changes that are requested, are the
// next message.
func (u *artifactUI) apply(ctx context.Context, m artifact.Meta, dec ui.ArtifactDecision) (string, error) {
	if u.held != nil && slices.Contains([]ui.ArtifactAction{ui.ArtifactApprove, ui.ArtifactReject, ui.ArtifactRequestChanges, ui.ArtifactSendComments}, dec.Action) {
		return u.held(func(ctx context.Context) (string, error) { return u.after.apply(ctx, m, dec) }), nil
	}
	var status artifact.Status
	var note, shown string
	name, before := ui.TermSafe(m.Name), u.app.Authorizer.Mode()
	switch dec.Action {
	case ui.ArtifactApprove:
		// The model may have gone on with it while the user read, or until its turn was over.
		if now, err := u.store.Get(m.ID); err != nil || now.Revision != m.Revision {
			return "", cmp.Or(err, fmt.Errorf("not approved: you have read revision %d of %s, and there is revision %d by now · /artifacts shows it", m.Revision, name, now.Revision))
		}
		mode := agent.Mode(dec.Mode)
		if err := u.app.Authorizer.SetMode(mode); err != nil {
			return "", err
		}
		status = artifact.StatusApproved
		note = fmt.Sprintf("The user approved plan %q (revision %d) in /artifacts; permission mode is now %s. Implement the plan.", m.Name, m.Revision, artifact.ModeLabel(mode))
		shown = fmt.Sprintf("✓ approved %s · mode %s", name, artifact.ModeLabel(mode))
	case ui.ArtifactReject:
		status = artifact.StatusRejected
		note = fmt.Sprintf("The user rejected plan %q (revision %d) in /artifacts.", m.Name, m.Revision)
		if r := strings.TrimSpace(dec.Reason); r != "" {
			note += " Reason: " + r
		}
		shown = "✗ rejected " + name
	case ui.ArtifactRequestChanges:
		status = artifact.StatusChangesRequested
		note = fmt.Sprintf("The user requested changes to plan %q (revision %d): revise it with artifact_write and call plan_submit again.", m.Name, m.Revision)
		shown = "changes requested on " + name
		*u.next = fmt.Sprintf("Revise the plan %q as I asked and submit it again.", m.Name)
	case ui.ArtifactSendComments:
		*u.next = fmt.Sprintf("Address my comments on the artifact %q and write a new revision of it.", m.Name)
		return "", nil
	default:
		return "", nil
	}
	if _, err := u.store.SetStatus(m.ID, status, dec.Reason); err != nil {
		_ = u.app.Authorizer.SetMode(before) // nothing was approved
		return "", err
	}
	u.session.AddUserContext(ui.ContextBlock("artifact_decision", note))
	u.active.saveBestEffort(ctx, u.app, u.session)
	if *u.next != "" {
		return shown, nil
	}
	return shown + " (kode reads it with your next message)", nil
}

// deliverComments puts comments the agent has not seen into the next user
// message, and returns how many. Comments are marked delivered only after the
// session is saved so a failed save or crash does not lose them.
func (u *artifactUI) deliverComments(ctx context.Context) int {
	_, n, err := u.store.TakeContextBlock(ctx, func(block string) bool {
		before := u.session.History()
		u.session.AddUserContext(block)
		if u.active.saveBestEffort(ctx, u.app, u.session) {
			return true
		}
		u.session.Restore(u.session.Prefix(), before)
		return false
	})
	if err != nil {
		msg := "artifact comments not sent: " + err.Error()
		if n > 0 {
			msg = "some artifact comments could not be updated: " + err.Error()
		}
		u.app.warnOnce(msg)
	}
	return n
}

func (u *artifactUI) detail(m artifact.Meta) string {
	parts := []string{string(m.Kind)}
	if m.Kind == artifact.KindMedia {
		parts = append(parts, fmt.Sprintf("%d KB", (m.Size+1023)/1024))
	} else {
		parts = append(parts, fmt.Sprintf("rev %d", m.Revision), fmt.Sprintf("%d lines", m.Lines))
		if m.Kind == artifact.KindPlan {
			parts = append(parts, strings.ReplaceAll(string(m.Status), "_", " "))
		}
		if open, err := u.store.Open(m.ID); err == nil && len(open) > 0 {
			parts = append(parts, fmt.Sprintf("%d new %s", len(open), textutil.Plural(len(open), "comment", "comments")))
		}
	}
	if m.From != "" {
		parts = append(parts, "on "+m.From)
	}
	return strings.Join(append(parts, ago(m.UpdatedAt, u.now())), " · ")
}

// ago says how long ago t was, briefly.
func ago(t, now time.Time) string {
	switch d := now.Sub(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	}
	return t.Local().Format(time.DateOnly)
}

func (u *artifactUI) plainList(list []artifact.Meta) string {
	var b strings.Builder
	b.WriteString("artifacts:")
	for _, m := range list {
		fmt.Fprintf(&b, "\n  %s  %s", ui.TermSafe(m.Name), u.detail(m))
	}
	b.WriteString("\n/artifacts <name> prints one")
	return b.String()
}

func (u *artifactUI) preview(m artifact.Meta) (string, error) {
	if m.Kind == artifact.KindMedia {
		return "", nil
	}
	return u.store.Content(m.ID)
}

// edit opens m in $VISUAL/$EDITOR (the list has handed the terminal over)
// on a private copy; a changed copy becomes the next revision. Media opens
// in the system viewer instead.
func (u *artifactUI) edit(ctx context.Context, m artifact.Meta) (string, error) {
	if m.Kind == artifact.KindMedia {
		path, err := u.store.MediaPath(m.ID)
		if err != nil {
			return "", err
		}
		return "opened " + ui.TermSafe(m.Name) + " in the system viewer", u.openFile(ctx, path)
	}
	if u.held != nil { // it takes the whole terminal
		return "", errors.New("your editor opens once this turn is over")
	}
	text, err := u.store.Content(m.ID)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Join(u.store.Dir(), m.ID), "edit-*.md")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, werr := f.WriteString(text)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return "", werr
	}
	argv := u.editor
	if len(argv) == 0 {
		argv = config.TerminalEditor()
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return "", fmt.Errorf("editor %q not found: set $VISUAL or $EDITOR", ui.TermSafe(argv[0]))
	}
	code, err := u.runTerminal(ctx, procgroup.Spec{
		Path: bin,
		Args: append(slices.Clone(argv[1:]), tmp),
		Dir:  u.app.Workspace.WorktreeRoot,
		Env:  config.ChildEnv(u.app.Config),
	})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return fmt.Sprintf("%s exited with status %d; nothing saved", filepath.Base(bin), code), nil
	}
	edited, err := os.ReadFile(tmp)
	if err != nil {
		return "", err
	}
	if string(edited) == text {
		return "no changes", nil
	}
	next, err := u.store.Revise(m.ID, string(edited))
	if err != nil {
		return "", err
	}
	u.session.AddUserContext(ui.ContextBlock("artifact_decision", fmt.Sprintf("The user edited %s %q in their editor; it is now revision %d (artifact_read shows it).", m.Kind, m.Name, next.Revision)))
	return fmt.Sprintf("saved your edit as revision %d of %s", next.Revision, ui.TermSafe(m.Name)), nil
}

// openMedia draws an image inline in classic mode when the terminal shows
// images; otherwise, after asking, it opens the file in the system viewer.
func (u *artifactUI) openMedia(ctx context.Context, m artifact.Meta) (string, error) {
	path, err := u.store.MediaPath(m.ID)
	if err != nil {
		return "", err
	}
	if !u.prompter.Fullscreen() && u.renderer.ImageFile(path, m.Name) {
		return "", nil
	}
	if !u.prompter.CanAnswer() {
		return "media file: " + ui.TermSafe(path), nil
	}
	yes, err := u.prompter.Confirm(ctx, "Open "+ui.TermSafe(m.Name)+" in the system viewer?")
	if err != nil || !yes {
		return "", err
	}
	if err := u.openFile(ctx, path); err != nil {
		return "", err
	}
	return "opened " + ui.TermSafe(m.Name) + " in the system viewer", nil
}

// openWithSystem starts the platform's opener for path in the background:
// open on macOS, xdg-open elsewhere. A viewer it starts outlives it.
func (a *app) openWithSystem(ctx context.Context, path string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	bin, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%s not found", name)
	}
	runCtx := context.WithoutCancel(ctx)
	go func() {
		defer crash.Recover()
		res, err := procgroup.Run(runCtx, procgroup.Spec{Path: bin, Args: []string{path}, Env: config.MinimalChildEnv()})
		if (err != nil || res.ExitCode != 0) && a.Logger != nil {
			a.Logger.Warn("system viewer failed", zap.String("opener", name), zap.Int("exit", res.ExitCode), zap.Error(err))
		}
	}()
	return nil
}
