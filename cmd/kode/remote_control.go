package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// Remote control shows the session that the user is in on the page of kode web, so that they go
// on with it from the phone. The session moves into the background for that, and this terminal
// opens it there, so both show the same. Its process serves the page, unless another one does.

// arrival is what a session takes along from the terminal where it was.
type arrival struct {
	Draft ui.Unsent `json:"draft"`          // what stood in the input box
	Goal  bool      `json:"goal,omitempty"` // it was at work on one, which goes on
	Loop  bool      `json:"loop,omitempty"` // and the same for /loop
	// Begins says that a message waits there with which a turn begins or goes on.
	Begins bool `json:"begins,omitempty"`
	movingTeams
	ended bool // it did not move: the process before was ended, see leftBehind
}

// movingTeams is what worked beside the conversation: the teams that go on with it in its new process,
// and what ends with the old one.
type movingTeams struct {
	Swarm    bool   `json:"swarm,omitempty"`
	Teamwork string `json:"teamwork,omitempty"` // the id of the run
	// Mode is that of the run, which the user has chosen for it: the session may be in another one.
	Mode agent.Mode `json:"teamwork_mode,omitempty"`
	// Ends names the commands and the sub-agents that only the old process ran, in lines.
	Ends string `json:"ends,omitempty"`
}

func (a *app) teamsThatMove() (t movingTeams) {
	crew := a.swarm().Crew()
	t.Swarm = crew != nil && !crew.Ended() && !crew.Paused()
	if run := a.teamwork().at(); run != nil {
		t.Teamwork, t.Mode = run.id, run.mode.Mode()
	}
	tasks, commands := a.besideTurn()
	t.Ends = strings.Join(append(commands, tasks...), "\n")
	return t
}

// letTeamsGo has the teams wait, for another process to go on with them. One that the user has paused is
// let go of as well: only one process can have it.
func (a *app) letTeamsGo() error { return errors.Join(a.swarm().letGo(), a.teamwork().letGo()) }

// takeTeams has the teams go on that another process has let go, but for those that had ended by then.
func (a *app) takeTeams(ctx context.Context, t movingTeams) (err error) {
	if s := a.swarm(); s != nil {
		s.mu.Lock()
		gone := s.gone
		s.mu.Unlock()
		err = a.once(s.ctx, gone, func() (err error) {
			if s.Crew() == nil { // the session itself was not opened anew
				err = s.restore(ctx, s.active.currentID())
			}
			if crew := s.Crew(); t.Swarm && err == nil && crew != nil && crew.Paused() {
				_, err = s.resume(ctx, "")
			}
			return err
		})
	}
	if t.Teamwork == "" {
		return err
	}
	var gone chan struct{}
	tw := a.teamwork()
	if run := tw.at(); run != nil {
		gone = run.done
	}
	twCtx := ctx
	if tw != nil && tw.ctx != nil {
		twCtx = tw.ctx
	}
	return errors.Join(err, a.once(twCtx, gone, func() error {
		st, err := tw.engine.Status(ctx, t.Teamwork)
		if err != nil || over(st.State) {
			return err
		}
		return tw.drive(t.Teamwork, t.Mode)
	}))
}

// once runs do, and when something did not stop in time only once it has: two must not work at the
// same. The error comes as a notice then.
func (a *app) once(ctx context.Context, gone chan struct{}, do func() error) error {
	if gone == nil {
		return do()
	}
	go func() {
		defer crash.Recover()
		select {
		case <-gone:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		if err := do(); err != nil {
			a.warnOnce(err.Error())
		}
	}()
	return nil
}

const remoteUsage = "usage: /remote-control [off]"

// remoteControl is /remote-control in an ordinary session: it moves the session as /bg does, and
// this terminal goes with it.
func (m *mover) remoteControl(ctx context.Context, arg string) (string, error) {
	r := m.repl
	switch {
	case arg == "off":
		return "remote control is not on", nil
	case arg != "":
		return "", errors.New(remoteUsage)
	case !r.tty.IsTerminal():
		return "", errors.New("/remote-control needs a terminal; kode web shows the sessions without one")
	}
	const off = "remote control stays off"
	if ok, err := r.app.choosePageWay(ctx, r.prompter, r.renderer.Warn); err != nil || !ok {
		return off, err
	}
	if ok, err := m.leavesBehind(ctx, "Remote control"); err != nil || !ok {
		return off, err
	}
	r.opts.Remote = true
	id, err := m.move(ctx, "")
	if err != nil {
		r.opts.Remote = false
		return "", notMoved(err, "/remote-control")
	}
	m.moved, m.id, r.opts.after.view, r.opts.after.attach = true, id, false, id
	return "", m.sendUnsent(ctx, id)
}

// choosePageWay asks where the user will open the page from, the first time. ok is false when
// they have left that open.
func (a *app) choosePageWay(ctx context.Context, prompter *ui.Prompter, warn func(string)) (ok bool, err error) {
	home := a.Workspace.HomeDir
	// Written since this session began, perhaps.
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	if err != nil {
		return false, err
	}
	if wayOf(cfg.Web) != (webWay{}) || web.NewDoor(home).At() != "" {
		return true, nil
	}
	ways := newWebWays(prompter, home, cfg)
	way, ok, err := ways.ask(ctx, webWay{}, warn)
	if err != nil || !ok {
		return false, err
	}
	_, err = ways.save(way)
	return err == nil, err
}

// remoteControl is that of a session in the background. The methods do nothing on nil, which is
// a session that is not open yet.
type remoteControl struct {
	b    *bgSession
	app  *app
	door *web.Door

	mu    sync.Mutex
	stop  context.CancelFunc // nil while it is off
	over  chan struct{}      // closed once the page of this process is
	fails string             // why it cannot be opened
}

// arrive takes over what the session has brought along, and opens the panel of remote control
// for a user who has just turned it on.
func (b *bgSession) arrive(r *repl) {
	if b == nil {
		return
	}
	arrives := r.opts.Arrives
	if arrives == nil || !arrives.Goal { // one that a terminal has left: a process that comes after this one must not begin it again
		r.app.stopGoal(r.active.currentID())
	}
	if arrives == nil || !arrives.Loop {
		r.app.leaveLoop(r.active.currentID())
	}
	if arrives != nil {
		b.goOnWith(r, *arrives)
	}
	b.mu.Lock()
	b.here = true
	r.app.kept(keptTeams, r.active.currentID(), &b.teams) // or a team that is paused at once would stand there as one at work
	b.mu.Unlock()
	if arrives == nil || arrives.ended { // nobody has just come along
		return
	}
	b.changeLaunch(func(l *launchSettings) { l.Arrives = nil })
	if arrives.Draft.Text != "" {
		r.editor.SetDraft(arrives.Draft.Text, arrives.Draft.Images)
	}
	if !r.opts.Remote {
		return
	}
	b.cameAlong.Store(true)
	go func() {
		defer crash.Recover()
		for !b.isAttached() {
			select {
			case <-b.life.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		said, err := b.remote.panel(b.life)
		if err != nil {
			said = err.Error()
		}
		r.activity.Info(said)
	}()
}

// changeLaunch changes what the next process of the session starts with.
func (b *bgSession) changeLaunch(change func(l *launchSettings)) {
	b.write("note the launch settings", func(ctx context.Context, id string) error {
		row, err := b.store.Find(ctx, id)
		if err != nil {
			return err
		}
		var l launchSettings
		if err := json.Unmarshal(row.Launch, &l); err != nil {
			return err
		}
		change(&l)
		raw, err := json.Marshal(l)
		if err != nil {
			return err
		}
		return b.store.SetLaunch(ctx, id, raw, row.Unwatched)
	})
}

func (c *remoteControl) on() bool { return c != nil && c.app.remoteOn.Load() }

func (c *remoteControl) start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		return
	}
	ctx, stop := context.WithCancel(c.b.life)
	over := make(chan struct{})
	c.stop, c.over = stop, over
	c.app.remoteOn.Store(true)
	go func() {
		defer crash.Recover()
		defer close(over)
		c.serve(ctx)
	}()
}

// end turns it off, and returns once the page of this process is closed.
func (c *remoteControl) end() {
	c.mu.Lock()
	stop, over := c.stop, c.over
	c.stop = nil
	c.mu.Unlock()
	if stop == nil {
		return
	}
	c.app.remoteOn.Store(false)
	stop()
	<-over
}

// takeOverEvery is how often a session with remote control looks whether the process that serves
// the page is gone, to serve it itself. The page finds it under the same address.
const takeOverEvery = time.Second

func (c *remoteControl) serve(ctx context.Context) {
	for ctx.Err() == nil {
		_, release, err := c.door.Serving()
		if err == nil {
			err = c.open(ctx)
			release()
		}
		if errors.Is(err, web.ErrServing) {
			err = nil // it is there
		}
		c.failed(err)
		select {
		case <-ctx.Done():
		case <-time.After(takeOverEvery):
		}
	}
}

// open serves the page as kode web does, until ctx ends or it fails.
func (c *remoteControl) open(ctx context.Context) error {
	home := c.app.Workspace.HomeDir
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	if err != nil {
		return err
	}
	w := &webTerminal{door: c.door, out: c.b.errs, styles: ui.NewStyles(true), alone: true, ways: newWebWays(nil, home, cfg),
		more: "On the computer, kode logs " + c.b.id + " says more."}
	if w.sessions, err = newWebSessions(home, w.say); err != nil {
		return err
	}
	defer w.sessions.Close()
	w.sessions.within = c.b.id
	return w.open(ctx, wayOf(cfg.Web))
}

func (c *remoteControl) failed(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fails = ""; err != nil && !errors.Is(err, context.Canceled) {
		c.fails = err.Error()
	}
}

func (c *remoteControl) why() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fails
}

// remoteCommand is /remote-control in a session that is in the background.
func (b *bgSession) remoteCommand(ctx context.Context, arg string) (string, error) {
	return b.remote.command(ctx, arg)
}

// command is /remote-control in this session.
func (c *remoteControl) command(ctx context.Context, arg string) (string, error) {
	switch {
	case arg == "off" && !c.on():
		open, _ := c.stillOpen()
		return "remote control was not turned on in this session" + open, nil
	case arg == "off":
		return c.turnOff(), nil
	case arg != "":
		return "", errors.New(remoteUsage)
	}
	if !c.on() {
		r := c.b.repl
		if ok, err := c.app.choosePageWay(ctx, r.prompter, r.renderer.Warn); err != nil || !ok {
			return "remote control stays off", err
		}
		c.start()
		c.b.changeLaunch(func(l *launchSettings) { l.Remote = true })
	}
	return c.panel(ctx)
}

func (c *remoteControl) turnOff() string {
	c.end()
	c.b.changeLaunch(func(l *launchSettings) { l.Remote = false })
	open, others := c.stillOpen()
	if open == "" && others > 0 {
		return fmt.Sprintf("remote control is off, also for the %d other %s in the background, as this one kept the page open; the session goes on here", others, textutil.Plural(others, "session", "sessions"))
	}
	return "remote control is off; the session goes on here" + open
}

// stillOpen says who else keeps the page open, on which this session is, too: "" for nobody. others
// is how many sessions there are beside this one.
func (c *remoteControl) stillOpen() (open string, others int) {
	const keeps = " keeps the page open, where a device that is signed in reaches this session too. Turn it off there, or sign the device out"
	store := fleet.Open(c.app.Workspace.HomeDir)
	defer func() { _ = store.Close() }()
	rows, err := store.List(c.b.life)
	if err != nil {
		return "", 0
	}
	for _, row := range rows {
		if !row.Alive || row.ID == c.b.id {
			continue
		}
		if others++; launchOf(row).Remote {
			return "\nthe session " + cmp.Or(row.Name, row.ID) + keeps, others
		}
	}
	if c.door.At() != "" {
		return "\nkode web" + keeps, others
	}
	return "", others
}

// launchOf is how the next process of row starts.
func launchOf(row fleet.Session) (l launchSettings) {
	_ = json.Unmarshal(row.Launch, &l) // what cannot be read says so when it starts
	return l
}

// cameIn closes the panel, as the device of that name has signed in.
type cameIn string

func (d cameIn) Error() string { return string(d) + " is in" }

func (d cameIn) says() string {
	return string(d) + " is in, and remote control is on. /remote-control shows this again."
}

// panel shows how another device gets to this session, until one does or the user goes on.
func (c *remoteControl) panel(ctx context.Context) (said string, err error) {
	known, err := c.door.Devices()
	if err != nil {
		return "", err
	}
	code := ""
	for needs := len(known) == 0; ; {
		if needs {
			if code, err = c.door.NewCode(); err != nil {
				return "", err
			}
		}
		key, err := c.b.repl.prompter.Panel(c.until(ctx, known), "no", func(cols, rows int) []string { return c.lines(code, known, cols, rows) })
		needs = key == 'n'
		device, isIn := errors.AsType[cameIn](err)
		switch {
		case needs, errors.Is(err, errPanelChanges):
		case isIn:
			return device.says(), nil
		case errors.Is(err, ui.ErrStoodBack):
			return c.inWords(code, known), nil
		case err != nil:
			return "", err
		case key == 'o':
			return c.turnOff(), nil
		case key == 0:
			return "remote control is on. /remote-control shows how to get in, /remote-control off ends it.", nil
		}
	}
}

// inWords is what the panel showed, for a user who has gone for the phone when it had to make room
// for the work. Without that they came back to nothing, and had a code that they did not know.
func (c *remoteControl) inWords(code string, known []web.Device) string {
	address := c.door.At()
	switch {
	case address == "":
		return "remote control is on. /remote-control shows how to get in."
	case code == "" || !c.door.CodeOpen():
		return "remote control is on. " + address + "/#chat/" + c.b.id + " opens this conversation on a device that is signed in; /remote-control gives another one a code."
	}
	go c.tellWhoComes(known)
	device, again := "phone", "one to scan"
	if web.OpensHere(address) {
		device, again = "computer", "a new one"
	}
	return fmt.Sprintf("remote control is on. On the %s, open %s and type %s. It works once, for 5 minutes; /remote-control shows %s.", device, address, code, again)
}

// tellWhoComes waits for the device that signs in with the code which inWords has named.
func (c *remoteControl) tellWhoComes(known []web.Device) {
	defer crash.Recover()
	ctx, stop := context.WithTimeout(c.b.life, web.CodeLife)
	defer stop()
	for ctx.Err() == nil {
		shown := c.until(ctx, known)
		<-shown.Done()
		if device, isIn := errors.AsType[cameIn](context.Cause(shown)); isIn {
			c.b.repl.activity.Info(device.says())
			return
		}
	}
}

var errPanelChanges = errors.New("the panel shows something else now")

// until is ctx until a device signs in that is not one of known, or until something changes that
// the panel shows.
func (c *remoteControl) until(ctx context.Context, known []web.Device) context.Context {
	ctx, stop := context.WithCancelCause(ctx)
	state := func() string { return fmt.Sprint(c.door.At(), c.why(), c.door.CodeOpen()) }
	go func() {
		defer crash.Recover()
		for shown := state(); ctx.Err() == nil; {
			now, err := c.door.Devices()
			new := slices.IndexFunc(now, func(d web.Device) bool {
				return !slices.ContainsFunc(known, func(k web.Device) bool { return k.ID == d.ID })
			})
			if err == nil && new >= 0 {
				stop(cameIn(now[new].Name))
				return
			}
			if state() != shown {
				stop(errPanelChanges)
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
		}
	}()
	return ctx
}

// qrRows is how many rows the panel has beside the picture of the address.
const qrRows = 14

func (c *remoteControl) lines(code string, known []web.Device, cols, rows int) []string {
	styles := c.b.repl.styles
	out := []string{"", "  " + styles.Bold("Remote control is on"), ""}
	address := c.door.At()
	link := address + "/#" + strings.Trim(strings.ReplaceAll(code, "-", "")+"/"+c.b.id, "/")
	switch why := c.why(); {
	case address == "" && why != "":
		for row := range strings.Lines(ui.WrapPlainWords(ui.SingleLineTermSafe("The page cannot be opened: "+why), cols-4)) {
			out = append(out, "  "+styles.Warn(strings.TrimSpace(row)))
		}
		out = append(out, "  "+styles.Dim("kode tries again by itself. kode web asks for another way."))
	case address == "":
		out = append(out, "  "+styles.Dim("The page opens…"))
	case code == "":
		out = append(out, "  "+styles.Accent(address+"/#chat/"+c.b.id), "  "+styles.Dim("opens this conversation on a device that is signed in"))
	case !c.door.CodeOpen():
		out = append(out, "  This code has ended. n makes a new one.")
	case web.OpensHere(address):
		out = append(out, "  Open this on this computer. It works once, for 5 minutes.", "  "+styles.Accent(link), "  or open   "+styles.Accent(address), "  and type  "+styles.Accent(code))
	default:
		qr, err := web.QR(link)
		if picture := styles.QR(qr, "  "); err == nil && len(picture)+qrRows <= rows {
			out = append(append(out, "  Scan this with the phone. It works once, for 5 minutes."), picture...)
			out = append(out, "  or open   "+styles.Accent(address), "  and type  "+styles.Accent(code))
		} else { // there is no room for the picture
			out = append(out, "  On the phone, open  "+styles.Accent(address), "  and type            "+styles.Accent(code), "  "+styles.Dim("It works once, for 5 minutes. A larger window shows a code to scan."))
		}
	}
	if len(known) > 0 {
		names := make([]string, 0, len(known))
		for _, d := range known {
			names = append(names, d.Name+", "+lastHere(d.Seen))
		}
		out = append(out, "", "  Devices   "+ui.SingleLineTermSafe(strings.Join(names, "   ")), "            "+styles.Dim("kode web signs one out"))
	}
	return append(out, "", "  "+styles.Dim(fmt.Sprintf("n %s · o turn it off · esc go on here", map[bool]string{true: "a code for another device", false: "a new code"}[code == ""])), "")
}
