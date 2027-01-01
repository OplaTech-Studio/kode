package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// webWay is where the page of kode web is opened from.
type webWay struct {
	listen    string // "" for this computer alone
	url       string // an address of the user with HTTPS in front of it
	tailscale bool
}

func wayOf(cfg config.WebConfig) webWay {
	return webWay{listen: cfg.Listen, url: cfg.URL, tailscale: cfg.Tailscale}
}

// The ways as /config names them.
const (
	wayTailscale = "tailscale"
	wayHere      = "computer"
	wayNetwork   = "network"
	wayAddress   = "address"
)

func (w webWay) name() string {
	switch {
	case w.tailscale:
		return wayTailscale
	case w.url != "":
		return wayAddress
	case w.listen != "" && !web.StaysHere(w.listen):
		return wayNetwork
	default:
		return wayHere
	}
}

// check refuses what does not go together, whether it comes from the flags or from the config.
func (w webWay) check() error {
	switch {
	case w.tailscale && w.url != "":
		return errors.New("the way over Tailscale has an address of its own: leave out --url, or web.url in ~/.kode/config.yaml")
	case w.tailscale && w.listen != "" && !web.StaysHere(w.listen):
		return fmt.Errorf("with Tailscale only this computer may reach kode directly, and %s opens it to a whole network without HTTPS: "+
			"leave out --listen, or web.listen in ~/.kode/config.yaml", w.listen)
	}
	return nil
}

// webWays asks the user where they will open kode from.
type webWays struct {
	prompter  *ui.Prompter
	tailscale *web.Tailscale // nil when it is not on this computer
	addresses func() []netAddress
	path      string // of the config file
}

// netAddress is an address that this computer has in a private network.
type netAddress struct{ ip, network string }

// tailscaleNote is the file with the process that passes the page on, see web.EndLeft.
func tailscaleNote(home string) string { return filepath.Join(home, "web", "tailscale.json") }

func newWebWays(prompter *ui.Prompter, home string, cfg config.Config) *webWays {
	w := &webWays{prompter: prompter, tailscale: web.FindTailscale(exec.LookPath, config.ChildEnv(cfg)), addresses: privateAddresses, path: filepath.Join(home, "config.yaml")}
	if w.tailscale != nil {
		w.tailscale.NoteAt(tailscaleNote(home))
	}
	return w
}

// privateAddresses lists where others in the same network reach this computer.
func privateAddresses() (out []netAddress) {
	networks, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, n := range networks {
		addrs, err := n.Addrs()
		if err != nil || n.Flags&net.FlagUp == 0 {
			continue
		}
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
				out = append(out, netAddress{ip: prefix.Addr().String(), network: n.Name})
			}
		}
	}
	return out
}

// noHTTPS is the price of the page in a private network.
const noHTTPS = "No HTTPS here: no notifications, and others on that network can read along."

// wayChoices are the ways, each with its price.
var wayChoices = []slash.SettingChoice{
	{Value: wayTailscale, Name: "Another device, over Tailscale", Does: "with HTTPS, for your own devices alone"},
	{Value: wayHere, Name: "This computer only", Does: "http://localhost:7717"},
	{Value: wayNetwork, Name: "My home network, or WireGuard", Does: "no HTTPS: others can read along"},
	{Value: wayAddress, Name: "The internet, at my own address", Does: "needs HTTPS in front"},
}

// found says what became of Tailscale on this computer, and whether it can be used now.
func (w *webWays) found(ctx context.Context) (says string, ready bool) {
	if w.tailscale == nil {
		return "not here yet: tailscale.com/download", false
	}
	name, err := w.tailscale.Name(ctx)
	if err != nil {
		return "on this computer, but not ready", false
	}
	return "https://" + termSafe(name) + " (found)", true
}

// choices are the ways with what this computer has for them, those that work now before one that
// needs to be installed.
func (w *webWays) choices(ctx context.Context, now webWay) ([]slash.SettingChoice, []ui.PickItem) {
	name, ready := w.found(ctx)
	choices := slices.Clone(wayChoices)
	if !ready {
		choices = append(choices[1:], choices[0])
	}
	items := make([]ui.PickItem, len(choices))
	for i, c := range choices {
		items[i] = ui.PickItem{Label: c.Name, Note: c.Does, Current: now != webWay{} && c.Value == now.name()}
		if c.Value == wayTailscale {
			items[i].Note, items[i].Start = name, ready && now == webWay{}
		}
	}
	return choices, items
}

// ask shows the ways until the user has chosen one that works or leaves. now is the one that
// is used so far.
func (w *webWays) ask(ctx context.Context, now webWay, say func(string)) (way webWay, ok bool, err error) {
	for {
		choices, items := w.choices(ctx, now)
		i, ok, err := w.prompter.Pick(ctx, "Where will you open kode from?", items)
		if err != nil || !ok {
			return now, false, err
		}
		way, ok, err := w.settle(ctx, choices[i].Value, now)
		if err == nil && ok {
			return way, true, nil
		}
		if errors.Is(err, ui.ErrInputInterrupted) || ctx.Err() != nil {
			return now, false, err
		}
		if err != nil {
			say(err.Error())
		}
	}
}

// settle asks what a way still needs. ok is false when the user has changed their mind.
func (w *webWays) settle(ctx context.Context, name string, now webWay) (way webWay, ok bool, err error) {
	switch name {
	case wayTailscale:
		if w.tailscale == nil {
			return now, false, errors.New("this computer has no Tailscale. Get it from tailscale.com/download, here and on the phone, and sign in on both with the same account")
		}
		_, err := w.tailscale.Name(ctx)
		return webWay{tailscale: true}, err == nil, err
	case wayNetwork:
		return w.pickNetwork(ctx, now)
	case wayAddress:
		url, ok, err := w.prompter.AskLine(ctx, "Your address, such as https://kode.example.com", now.url)
		if err == nil && ok {
			err = web.CheckURL(url)
		}
		return webWay{url: url}, ok && err == nil, err
	}
	return webWay{listen: web.DefaultListen}, true, nil
}

func (w *webWays) pickNetwork(ctx context.Context, now webWay) (webWay, bool, error) {
	list := w.addresses()
	_, port, _ := net.SplitHostPort(web.DefaultListen)
	at := func(a netAddress) string { return net.JoinHostPort(a.ip, port) }
	switch len(list) {
	case 0:
		return now, false, errors.New("this computer is in no private network now")
	case 1:
		return webWay{listen: at(list[0])}, true, nil
	}
	items := make([]ui.PickItem, len(list))
	for i, a := range list {
		items[i] = ui.PickItem{Label: a.ip, Note: termSafe(a.network), Current: at(a) == now.listen}
	}
	i, ok, err := w.prompter.Pick(ctx, "Which network is the other device in?", items)
	if err != nil || !ok {
		return now, false, err
	}
	return webWay{listen: at(list[i])}, true, nil
}

func (w *webWays) save(way webWay) (saved bool, err error) {
	return config.SaveWebWay(w.path, way.listen, way.url, way.tailscale)
}

// webSetting is the row of /config for kode web.
func (r *repl) webSetting() slash.Setting {
	cfg := r.app.Config
	var now atomic.Pointer[webWay]
	first := wayOf(cfg.Web)
	now.Store(&first)
	s := slash.Setting{
		Key: "web", Label: "Open kode on the phone, with kode web",
		Choices: wayChoices,
		Value:   func() string { return now.Load().name() },
	}
	s.Set = func(ctx context.Context, name string) (string, error) {
		ways := newWebWays(r.prompter, r.app.Workspace.HomeDir, cfg)
		way, ok, err := ways.settle(ctx, name, *now.Load())
		if err != nil || !ok {
			return "kode web: nothing changed", err
		}
		saved, err := ways.save(way)
		if err != nil {
			return "", err
		}
		now.Store(&way)
		return "kode web: " + s.Shown(name) + savedNote("web", cmp.Or(way.url, way.listen, name), ui.ShortenPath(ways.path, r.app.Workspace.UserHomeDir, 0), saved, nil) +
			" · kode web in a terminal opens it", nil
	}
	return s
}
