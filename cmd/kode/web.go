package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// webOptions are the flags of kode web.
type webOptions struct {
	given bool
	help  bool
	way   webWay
}

// webHelp is filled in with the PATH of the terminal that shows it, for each of the two files: a
// service has none of the user, and a session that begins there would find no go, node or brew.
const webHelp = `kode web: go on with your sessions from the phone, or in any browser.

  kode web                       asks where you will open it from, and shows a code to sign in
  kode web --tailscale           for your own devices, with HTTPS; runs tailscale serve while it is open
  kode web --listen <address>    for a private network, such as 192.0.2.7:7717; without HTTPS
  kode web --url <https://...>   for an address of your own; send it to ` + web.DefaultListen + ` from Caddy,
                                 nginx or a Cloudflare Tunnel, and pass the Host header on

What you choose is kept in ~/.kode/config.yaml, under web.

To have it run always, let systemd or launchd start it with one of the flags. Sessions in the
background then go on by themselves after the computer was started again. kode web in a
terminal shows a code for it. PATH is that of this terminal: sessions find their programs by it.

  Linux, ~/.config/systemd/user/kode-web.service:

    [Unit]
    Description=kode web
    [Service]
    Environment="PATH={systemd PATH}"
    ExecStart=%h/.local/bin/kode web --tailscale
    Restart=on-failure
    RestartSec=10
    KillMode=process
    [Install]
    WantedBy=default.target

    systemctl --user enable --now kode-web
    loginctl enable-linger            it runs on after you have signed out

  KillMode=process leaves the sessions running when the page is restarted.

  macOS, ~/Library/LaunchAgents/kode-web.plist:

    <?xml version="1.0" encoding="UTF-8"?>
    <plist version="1.0"><dict>
      <key>Label</key><string>kode-web</string>
      <key>ProgramArguments</key><array>
        <string>/Users/me/.local/bin/kode</string><string>web</string><string>--tailscale</string>
      </array>
      <key>EnvironmentVariables</key><dict>
        <key>PATH</key><string>{launchd PATH}</string>
      </dict>
      <key>RunAtLoad</key><true/>
      <key>KeepAlive</key><true/>
      <key>AbandonProcessGroup</key><true/>
    </dict></plist>

    launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/kode-web.plist
`

// webHelpFor is webHelp with path in its files.
func webHelpFor(path string) string {
	return strings.NewReplacer("{systemd PATH}", strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(path), "{launchd PATH}", html.EscapeString(path)).Replace(webHelp)
}

// parseWebCommand reads kode web. ok is false for any other command line.
func parseWebCommand(args []string) (opts cliOptions, ok bool, err error) {
	if len(args) == 0 || args[0] != "web" {
		return opts, false, nil
	}
	opts.Web.given = true
	fs := flag.NewFlagSet("kode web", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.Web.way.listen, "listen", "", "address to listen on")
	fs.StringVar(&opts.Web.way.url, "url", "", "address that people open")
	fs.BoolVar(&opts.Web.way.tailscale, "tailscale", false, "serve it to the devices in the tailnet")
	switch err := fs.Parse(args[1:]); {
	case errors.Is(err, flag.ErrHelp):
		opts.Web.help = true
		return opts, true, nil
	case err != nil:
		return opts, true, flagError(fs, err)
	case fs.NArg() > 0:
		return opts, true, errors.New("usage: kode web [--tailscale | --listen <address> | --url <address>]; a prompt that begins with this word needs quotes: kode \"web ...\"")
	}
	return opts, true, opts.Web.way.check()
}

// errAnotherWay ends the page for the user to choose where they open it from.
var errAnotherWay = errors.New("another address")

// runWeb is kode web: it serves the page until the user ends it, and shows how another device
// gets in.
func runWeb(ctx context.Context, opts cliOptions, stdin io.Reader, stdout, _ io.Writer) error {
	if opts.Web.help {
		_, err := io.WriteString(stdout, webHelpFor(config.SearchPath()))
		return err
	}
	home, err := opts.HomeDir, error(nil)
	if home == "" {
		if home, err = config.DefaultHomeDir(); err != nil {
			return err
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	if err != nil {
		return err
	}
	tty := ui.NewOSTerminal(stdin, stdout)
	styles := ui.NewStyles(!isTerminalWriter(stdout))
	editor := ui.NewEditor(ui.EditorOptions{In: stdin, Out: stdout, Terminal: tty, Styles: styles})
	w := &webTerminal{door: web.NewDoor(home), out: stdout, in: stdin, tty: tty, editor: editor, styles: styles, alone: !tty.IsTerminal() || !isTerminalWriter(stdout)}
	w.ways = newWebWays(ui.NewPrompter(ui.PrompterOptions{Editor: editor, Out: stdout, Styles: w.styles}), home, cfg)
	if w.sessions, err = newWebSessions(home, w.say); err != nil {
		return err
	}
	defer w.sessions.Close()
	at, release, err := w.door.Serving()
	if errors.Is(err, web.ErrServing) {
		return w.asGuest(ctx, at)
	}
	if err != nil {
		return err
	}
	defer release()
	web.EndLeft(tailscaleNote(home))
	way := opts.Web.way
	if w.byFlags = way != (webWay{}); !w.byFlags {
		way = wayOf(cfg.Web)
	}
	if w.alone {
		return w.open(ctx, way)
	}
	return w.openAnyWay(ctx, way)
}

// openAnyWay serves the page for way, or for the one that the user chooses when that is none
// or does not work, until they leave.
func (w *webTerminal) openAnyWay(ctx context.Context, way webWay) error {
	for ask := way == (webWay{}); ; ask = true {
		if ask {
			next, ok, err := w.ways.ask(ctx, way, w.warn)
			if errors.Is(err, ui.ErrInputInterrupted) {
				return nil
			}
			if err != nil || !ok {
				return err
			}
			way, w.byFlags = next, false
			if _, err := w.ways.save(way); err != nil {
				w.warn("not saved: " + err.Error())
			}
		}
		err := w.open(ctx, way)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if !errors.Is(err, errAnotherWay) {
			w.warn(err.Error())
		}
	}
}

// open serves the page for way until the user leaves, or chooses another one.
func (w *webTerminal) open(ctx context.Context, way webWay) error {
	if err := way.check(); err != nil {
		return err
	}
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	listen := cmp.Or(way.listen, web.DefaultListen)
	var urls []string
	if way.url != "" {
		urls = []string{way.url}
	}
	if way.tailscale {
		if w.ways.tailscale == nil {
			return errors.New("this computer has no Tailscale: get it from tailscale.com/download")
		}
		address, err := w.ways.tailscale.Address(ctx)
		if err != nil {
			return err
		}
		urls = []string{address}
	}
	server, err := web.New(web.Options{Door: w.door, Listen: listen, URLs: urls, Machine: machineName(), Log: w.say, More: w.more, Client: httpclient.New(), Push: web.NewPushClient(), Sessions: w.sessions})
	if err != nil {
		return err
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if errors.Is(err, syscall.EADDRINUSE) {
		host, _, _ := net.SplitHostPort(listen)
		where := "in ~/.kode/config.yaml, as web.listen:"
		if w.byFlags {
			where = "with --listen"
		}
		return fmt.Errorf("another program uses %s already: end it, or give kode another port %s %s", listen, where, net.JoinHostPort(host, "7718"))
	}
	if err != nil {
		return fmt.Errorf("%w; this computer may have another address now", err)
	}
	var serving sync.WaitGroup
	serving.Go(func() {
		defer crash.Recover()
		end(server.Serve(ctx, l))
	})
	serving.Go(func() {
		defer crash.Recover()
		w.sessions.keepGoing(ctx)
	})
	defer func() { end(nil); serving.Wait() }()
	if way.tailscale {
		stop, err := w.passOn(ctx, urls[0], listen, reachEvery)
		if err != nil {
			return err
		}
		defer stop()
	}
	w.address = web.Address(listen, urls...)
	if err := w.door.ServesAt(w.address); err != nil {
		return err
	}
	return w.run(ctx, w.about(ctx, way, server, listen))
}

// passAgain is the longest that passOn waits before it has Tailscale try again.
const passAgain = 5 * time.Minute

// passOn has Tailscale pass address on to listen until stop. When that ends by itself it begins
// again after pause, and later each time: who is away could not get in any more.
func (w *webTerminal) passOn(ctx context.Context, address, listen string, pause time.Duration) (stop func(), err error) {
	ctx, end := context.WithCancel(ctx)
	ended := make(chan string, 1)
	begin := func() (stop func(), err error) {
		return w.ways.tailscale.Serve(ctx, address, listen, w.sayAll, func(said string) { ended <- strings.Join(strings.Fields(said), " ") })
	}
	stopNow, err := begin()
	if err != nil {
		end()
		return nil, err
	}
	var again sync.WaitGroup
	again.Go(func() {
		defer crash.Recover()
		defer func() { stopNow() }()
		for wait, began := pause, time.Now(); ; began = time.Now() {
			select {
			case <-ctx.Done():
				return
			case said := <-ended:
				w.warn("Tailscale does not pass the page on any more, kode tries again. " + said)
			}
			if time.Since(began) > passAgain {
				wait = pause
			}
			for err, said := error(nil), ""; ; wait = min(2*wait, passAgain) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				var next func()
				if next, err = begin(); err == nil {
					stopNow = next
					break
				}
				if ctx.Err() == nil && err.Error() != said {
					said = err.Error()
					w.warn(said)
				}
			}
			wait = min(2*wait, passAgain)
			w.say("Tailscale passes the page on again.")
		}
	})
	return func() { end(); again.Wait() }, nil
}

// about says what the user has to know about the way, under the address.
func (w *webTerminal) about(ctx context.Context, way webWay, server *web.Server, listen string) []string {
	switch way.name() {
	case wayTailscale:
		return []string{w.styles.Dim("For the devices that are signed in to Tailscale as you are. tailscale serve runs while this is open.")}
	case wayNetwork:
		return []string{w.styles.Dim(noHTTPS)}
	case wayAddress:
		lines := []string{w.styles.Dim("Send that address to http://" + listen)}
		if !web.StaysHere(listen) {
			lines = append(lines, w.styles.Dim("http://"+listen+" has no HTTPS: others on that network can open it too, and read along."))
		}
		secure, err := server.Reach(ctx, way.url)
		if err == nil {
			return append(lines, w.reached(way.url, secure, err))
		}
		go func() {
			defer crash.Recover()
			w.untilReached(ctx, way.url, server.Reach, err)
		}()
		return append(lines, w.reached(way.url, secure, err))
	}
	return nil
}

// reached says which of the two that an address needs is there.
func (w *webTerminal) reached(address string, secure bool, err error) string {
	yes, no := w.styles.Accent("✓")+" ", w.styles.Warn("✗")+" "
	plain := web.IsPlain(address)
	switch {
	case plain && err != nil:
		return no + "it does not reach this kode: " + ui.SingleLineTermSafe(err.Error())
	case plain:
		return yes + "it reaches this kode   " + no + noHTTPS
	case !secure:
		return no + "it does not answer over HTTPS: " + ui.SingleLineTermSafe(err.Error())
	case err != nil:
		return yes + "it answers over HTTPS   " + no + "it does not reach this kode: " + ui.SingleLineTermSafe(err.Error())
	}
	return yes + "it answers over HTTPS   " + yes + "it reaches this kode"
}

// reachEvery is how often an address that does not lead here is tried again.
const reachEvery = 5 * time.Second

// untilReached tries until the address leads here, and says when it does or fails otherwise.
func (w *webTerminal) untilReached(ctx context.Context, address string, try func(context.Context, string) (bool, error), before error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(reachEvery):
		}
		secure, err := try(ctx, address)
		if ctx.Err() != nil {
			return
		}
		if err == nil || err.Error() != before.Error() {
			w.print("  " + w.reached(address, secure, err))
		}
		if before = err; err == nil {
			return
		}
	}
}

// asGuest makes codes for the kode web that serves the page already.
func (w *webTerminal) asGuest(ctx context.Context, at string) error {
	if w.address, w.guest = at, true; at == "" {
		return errors.New("kode web runs already in another terminal, which asks where you will open it from")
	}
	return w.run(ctx, []string{w.styles.Dim("Another kode web serves it. This one makes codes for it and shows the devices.")})
}

// webTerminal is what kode web shows in the terminal, and the keys that it takes there.
type webTerminal struct {
	door     *web.Door
	sessions *webSessions
	ways     *webWays
	out      io.Writer
	in       io.Reader
	tty      *ui.OSTerminal
	editor   *ui.Editor
	styles   ui.Styles
	alone    bool // nobody sees it or types: it runs as a service
	address  string
	guest    bool   // another kode web serves the page
	more     string // see web.Options
	byFlags  bool   // the way is from the command line, where the config does not count

	mu sync.Mutex // guards out
}

func (w *webTerminal) print(lines ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = io.WriteString(w.out, strings.Join(lines, "\n")+"\n")
}

// say is a line about what happens on the page.
func (w *webTerminal) say(line string) { w.print("  " + w.styles.Dim(ui.SingleLineTermSafe(line))) }

func (w *webTerminal) warn(line string) { w.print("  " + w.styles.Warn(ui.SingleLineTermSafe(line))) }

// sayAll shows what a program says, line by line.
func (w *webTerminal) sayAll(text string) {
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			w.print("  " + termSafe(line))
		}
	}
}

// run shows the address with the lines of about, and takes keys until the user leaves.
func (w *webTerminal) run(ctx context.Context, about []string) error {
	if w.alone {
		// In the log of a service a code would be read by whoever reads that.
		w.print(append([]string{"kode is open at " + termSafe(w.address), "run kode web in a terminal for a sign-in code"}, about...)...)
		if w.guest {
			return web.ErrServing
		}
		<-ctx.Done()
		return webEnded(ctx)
	}
	restore, err := w.tty.MakeCbreak()
	if err != nil {
		return err
	}
	defer restore()
	w.print("", "  kode is open at "+w.styles.Accent(w.address))
	for _, line := range about {
		w.print("  " + line)
	}
	keys := make(chan byte)
	ed := w.editor
	if ed == nil {
		opts := ui.EditorOptions{In: w.in, Out: w.out, Styles: w.styles}
		if w.tty != nil {
			opts.Terminal = w.tty
		}
		ed = ui.NewEditor(opts)
	}
	readCtx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	go func() {
		defer crash.Recover()
		for {
			got, err := ed.ReadKey(readCtx)
			if err != nil {
				return // the terminal is gone, and a signal says so too
			}
			for i := 0; i < len(got); i++ {
				b := got[i]
				select {
				case keys <- b:
				case <-readCtx.Done():
					return
				}
				if b == 'q' || b == 3 || b == 4 || b == otherAddressKey && !w.guest {
					return // what comes after it is for the list of the ways, or kode web ends
				}
			}
		}
	}()
	return w.keys(ctx, keys)
}

const otherAddressKey = 'a'

func webEnded(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// keys shows a code and does what the user presses until they leave.
func (w *webTerminal) keys(ctx context.Context, keys <-chan byte) error {
	ends, err := w.showCode()
	if err != nil {
		return err
	}
	var listed []web.Device
	for {
		select {
		case <-ctx.Done():
			return webEnded(ctx)
		case <-ends:
			if ends = nil; w.door.CodeOpen() {
				break
			}
			w.say("This code has ended. n makes a new one.")
		case key := <-keys:
			switch {
			case key == 'q' || key == 3 || key == 4:
				return nil
			case key == otherAddressKey && !w.guest:
				return errAnotherWay
			case key == 'n':
				if ends, err = w.showCode(); err != nil {
					return err
				}
				listed = nil
			case key == 'd':
				if listed, err = w.listDevices(); err != nil {
					return err
				}
			case key >= '1' && int(key-'1') < len(listed):
				w.signOut(listed[key-'1'])
				listed = nil
			}
		}
	}
}

// showCode makes a new code and shows it. The channel says when it is too old.
func (w *webTerminal) showCode() (<-chan time.Time, error) {
	code, err := w.door.NewCode()
	if err != nil {
		return nil, err
	}
	lines, link := []string{"", "  Scan this with the phone. It works once, for 5 minutes."}, w.address+"/#"+strings.ReplaceAll(code, "-", "")
	if web.OpensHere(w.address) { // no phone gets there
		lines = []string{"", "  Open this on this computer. It works once, for 5 minutes.", "  " + w.styles.Accent(link)}
	} else if rows, err := web.QR(link); err == nil {
		lines = append(lines, w.styles.QR(rows, "  ")...)
	}
	lines = append(lines, "  or open the address and type  "+w.styles.Accent(code), "")
	devices, err := w.door.Devices()
	if err != nil {
		return nil, err
	}
	if len(devices) > 0 {
		names := make([]string, 0, len(devices))
		for _, d := range devices {
			names = append(names, d.Name+", "+lastHere(d.Seen))
		}
		lines = append(lines, "  Devices   "+ui.SingleLineTermSafe(strings.Join(names, "   ")), "")
	}
	other := "a another address, "
	if w.guest {
		other = ""
	}
	w.print(append(lines, "  "+w.styles.Dim("n a new code, d devices, "+other+"q close"), "")...)
	return time.After(web.CodeLife), nil
}

func (w *webTerminal) listDevices() ([]web.Device, error) {
	devices, err := w.door.Devices()
	if err != nil {
		return nil, err
	}
	devices = devices[:min(len(devices), 9)] // a key has one digit
	if len(devices) == 0 {
		w.print("", "  No device has signed in yet.", "")
		return nil, nil
	}
	lines := []string{""}
	for i, d := range devices {
		lines = append(lines, fmt.Sprintf("  %d  %s  %s", i+1, ui.SingleLineTermSafe(d.Name), w.styles.Dim(lastHere(d.Seen))))
	}
	w.print(append(lines, "", "  "+w.styles.Dim("a number signs that device out, n a new code, q close"), "")...)
	return devices, nil
}

func (w *webTerminal) signOut(d web.Device) {
	if err := w.door.SignOut(d.ID); err != nil && !errors.Is(err, web.ErrNoDevice) {
		w.warn(err.Error())
		return
	}
	w.print("  " + ui.SingleLineTermSafe(d.Name) + " is signed out.")
}

// lastHere is when a device was here last, in the words of the page.
func lastHere(at time.Time) string {
	switch d := time.Since(at); {
	case d < 2*time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
