package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// webOptions are the flags of kode web.
type webOptions struct {
	given  bool
	listen string
	url    string
}

// parseWebCommand reads kode web. ok is false for any other command line.
func parseWebCommand(args []string) (opts cliOptions, ok bool, err error) {
	if len(args) == 0 || args[0] != "web" {
		return opts, false, nil
	}
	opts.Web.given = true
	fs := flag.NewFlagSet("kode web", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.Web.listen, "listen", "", "address to listen on")
	fs.StringVar(&opts.Web.url, "url", "", "address that people open")
	if err := fs.Parse(args[1:]); err != nil {
		return opts, true, flagError(fs, err)
	}
	if fs.NArg() > 0 {
		return opts, true, errors.New("usage: kode web [--listen <address>] [--url <address>]; a prompt that begins with this word needs quotes: kode \"web ...\"")
	}
	return opts, true, nil
}

// runWeb is kode web: it serves the page until the user ends it, and shows how another device
// gets in.
func runWeb(ctx context.Context, opts cliOptions, stdin io.Reader, stdout, _ io.Writer) error {
	home, err := opts.HomeDir, error(nil)
	if home == "" {
		if home, err = config.DefaultHomeDir(); err != nil {
			return err
		}
	}
	cfg, err := config.UserWeb(home)
	if err != nil {
		return err
	}
	listen, address := cmp.Or(opts.Web.listen, cfg.Listen, web.DefaultListen), cmp.Or(opts.Web.url, cfg.URL)
	var urls []string
	if address != "" {
		urls = []string{address}
	}
	tty := ui.NewOSTerminal(stdin, stdout)
	w := &webTerminal{door: web.NewDoor(home), out: stdout, tty: tty, styles: ui.NewStyles(!isTerminalWriter(stdout))}
	sessions, err := newWebSessions(home, w.say)
	if err != nil {
		return err
	}
	defer sessions.Close()
	server, err := web.New(web.Options{Door: w.door, Listen: listen, URLs: urls, Machine: machineName(), Log: w.say, Sessions: sessions})
	if err != nil {
		return err
	}
	at, release, err := w.door.Serving(web.Address(listen, urls...))
	if errors.Is(err, web.ErrServing) {
		w.address, w.guest = at, true
		return w.run(ctx, stdin)
	}
	if err != nil {
		return err
	}
	defer release()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("%w; another program may use this port, and --listen takes another one", err)
	}
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	go func() {
		defer crash.Recover()
		end(server.Serve(ctx, l))
	}()
	w.address = at
	return w.run(ctx, stdin)
}

// webTerminal is what kode web shows in the terminal, and the keys that it takes there.
type webTerminal struct {
	door    *web.Door
	out     io.Writer
	tty     *ui.OSTerminal
	styles  ui.Styles
	address string
	guest   bool // another kode web serves the page

	mu sync.Mutex // guards out
}

func (w *webTerminal) print(lines ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = io.WriteString(w.out, strings.Join(lines, "\n")+"\n")
}

// say is a line about what happens on the page.
func (w *webTerminal) say(line string) { w.print("  " + w.styles.Dim(line)) }

func (w *webTerminal) run(ctx context.Context, stdin io.Reader) error {
	if !w.tty.IsTerminal() || !isTerminalWriter(w.out) {
		// In the log of a service a code would be read by whoever reads that.
		w.print("kode is open at "+termSafe(w.address), "run kode web in a terminal for a sign-in code")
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
	if w.guest {
		w.print("  " + w.styles.Dim("Another kode web serves it. This one makes codes for it and shows the devices."))
	}
	keys := make(chan byte)
	go func() {
		defer crash.Recover()
		in := bufio.NewReader(stdin)
		for {
			key, err := in.ReadByte()
			if err != nil {
				return // the terminal is gone, and a signal says so too
			}
			select {
			case keys <- key:
			case <-ctx.Done():
				return
			}
		}
	}()
	return w.keys(ctx, keys)
}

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
			case key == 'q' || key == 4:
				return nil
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
	lines := []string{"", "  Scan this with the phone. It works once, for 5 minutes."}
	if rows, err := web.QR(w.address + "/#" + strings.ReplaceAll(code, "-", "")); err == nil {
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
		lines = append(lines, "  Devices   "+termSafe(strings.Join(names, "   ")), "")
	}
	w.print(append(lines, "  "+w.styles.Dim("n a new code, d devices, q close"), "")...)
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
		lines = append(lines, fmt.Sprintf("  %d  %s  %s", i+1, termSafe(d.Name), w.styles.Dim(lastHere(d.Seen))))
	}
	w.print(append(lines, "", "  "+w.styles.Dim("a number signs that device out, n a new code, q close"), "")...)
	return devices, nil
}

func (w *webTerminal) signOut(d web.Device) {
	if err := w.door.SignOut(d.ID); err != nil && !errors.Is(err, web.ErrNoDevice) {
		w.print("  " + w.styles.Warn(err.Error()))
		return
	}
	w.print("  " + termSafe(d.Name) + " is signed out.")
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
