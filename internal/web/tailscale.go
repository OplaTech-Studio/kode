package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// Tailscale is the program of that name on this computer. It gives the page an address with
// HTTPS that only the devices of the user can open.
type Tailscale struct {
	path string
	env  []string
	note string // the file that names the process which serves, "" for none
}

// NoteAt has Serve note its process in the file path, so that EndLeft finds it.
func (t *Tailscale) NoteAt(path string) { t.note = path }

// servingProcess is what that file holds.
type servingProcess struct {
	PID     int    `json:"pid"`
	Started string `json:"started"`
}

// EndLeft ends the process that is noted in the file note, of a kode web that was killed and could
// not end it. It would hold the port, so that the page got another address than the one that the
// phones know, and would pass on what comes there also when the user wants that no more. Nobody else
// may serve the page now.
func EndLeft(note string) {
	var left servingProcess
	if readState(note, &left) != nil {
		return
	}
	procgroup.EndGroup(left.PID, left.Started)
	_ = os.Remove(note)
}

// macTailscale is where the app for macOS has it, which puts nothing into PATH.
const macTailscale = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// FindTailscale returns nil when it is not here. look is exec.LookPath, and env what the
// program may see of the environment.
func FindTailscale(look func(string) (string, error), env []string) *Tailscale {
	for _, name := range []string{"tailscale", macTailscale} {
		if path, err := look(name); err == nil {
			return &Tailscale{path: path, env: env}
		}
	}
	return nil
}

// askTailscale is how long it may think about a question.
const askTailscale = 5 * time.Second

func (t *Tailscale) ask(ctx context.Context, into any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, askTailscale)
	defer cancel()
	res, err := procgroup.Run(ctx, procgroup.Spec{Path: t.path, Args: args, Env: t.env})
	if err == nil && res.ExitCode != 0 {
		err = errors.New(strings.TrimSpace(string(res.Stderr)))
	}
	if err == nil {
		err = json.Unmarshal(res.Stdout, into)
	}
	if err != nil {
		return fmt.Errorf("tailscale %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Name is the name of this computer for the devices of the user. The error says what they
// have to do first.
func (t *Tailscale) Name(ctx context.Context) (string, error) {
	var status struct {
		BackendState string
		Self         struct{ DNSName string }
	}
	if err := t.ask(ctx, &status, "status", "--json"); err != nil {
		return "", err
	}
	name := strings.TrimSuffix(status.Self.DNSName, ".")
	switch {
	case status.BackendState != "Running":
		return "", errors.New("Tailscale is here but not connected: open it, and sign in")
	case name == "":
		return "", errors.New("Tailscale has no name for this computer: turn on MagicDNS in its admin console, under DNS")
	}
	return name, nil
}

// servePorts are those that a page may have, the usual one first.
var servePorts = []string{"443", "8443", "10000"}

// port is the first one under which the user serves nothing else.
func (t *Tailscale) port(ctx context.Context) (string, error) {
	type serves struct{ TCP map[string]json.RawMessage }
	var now struct {
		serves
		Foreground map[string]serves
	}
	if err := t.ask(ctx, &now, "serve", "status", "--json"); err != nil {
		return "", err
	}
	free := slices.IndexFunc(servePorts, func(port string) bool {
		_, taken := now.TCP[port]
		for _, one := range now.Foreground {
			_, there := one.TCP[port]
			taken = taken || there
		}
		return !taken
	})
	if free < 0 {
		return "", errors.New("Tailscale serves other things under all of the ports " + strings.Join(servePorts, ", "))
	}
	return servePorts[free], nil
}

// Address is the one that kode web gets, and args what Serve has to run for it.
func (t *Tailscale) Address(ctx context.Context) (address string, err error) {
	name, err := t.Name(ctx)
	if err != nil {
		return "", err
	}
	port, err := t.port(ctx)
	if err != nil {
		return "", err
	}
	if port == servePorts[0] {
		return "https://" + name, nil
	}
	return "https://" + name + ":" + port, nil
}

// serveReady is what the program says once the address works.
const serveReady = "Available within your tailnet"

// Serve has Tailscale pass address, one that Address gave, on to listen, until stop. It runs
// in the foreground, and Tailscale forgets the address when it ends. A kode that is killed leaves
// it running, see EndLeft.
// What the program says before that, such as where to allow HTTPS, goes to say, and what it
// says at an end of its own to lost. Funnel, which opens it to the internet, is never used.
func (t *Tailscale) Serve(ctx context.Context, address, listen string, say, lost func(string)) (stop func(), err error) {
	o, err := parseOrigin(address)
	if err != nil {
		return nil, err
	}
	port := servePorts[0]
	if _, other, ok := strings.Cut(o.host, ":"); ok {
		port = other
	}
	run, err := procgroup.StartBackground(ctx, procgroup.Spec{Path: t.path, Args: []string{"serve", "--https=" + port, "http://" + listen}, Env: t.env}, procgroup.BackgroundOptions{})
	if err != nil {
		return nil, err
	}
	if t.note != "" {
		if info, err := procgroup.Inspect(run.PID()); err == nil {
			_ = writeState(t.note, servingProcess{PID: run.PID(), Started: info.Started}) // without it only EndLeft does nothing
		}
	}
	var at int64
	var said, last string // what it said that is not passed on yet, and the last that was
	pass := func(text string) {
		if text = strings.TrimSpace(text); text != "" {
			say(text)
			last = text
		}
	}
	for {
		out, next, _ := run.ReadSince(at)
		at = next
		said += string(out) // it may pause in the middle of a line
		if before, _, ok := strings.Cut(said, serveReady); ok {
			pass(before)
			go func() {
				defer crash.Recover()
				<-run.Done()
				if !run.State().Killed && ctx.Err() == nil {
					rest, _ := run.Tail(2000)
					lost(strings.TrimSpace(string(rest)))
				}
			}()
			return func() {
				run.Kill()
				if t.note != "" {
					_ = os.Remove(t.note)
				}
			}, nil
		}
		whole := strings.LastIndexByte(said, '\n') + 1
		pass(said[:whole])
		said = said[whole:]
		select {
		case <-ctx.Done():
			run.Kill()
			return nil, ctx.Err()
		case <-run.Done():
			out, _, _ := run.ReadSince(at)
			return nil, errors.New("tailscale serve ended: " + cmp.Or(strings.TrimSpace(said+string(out)), last))
		case <-time.After(100 * time.Millisecond):
		}
	}
}
