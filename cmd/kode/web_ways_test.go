package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// The ways that work come first: one over Tailscale does once that is there.
func TestTheWaysThatWorkComeFirst(t *testing.T) {
	t.Parallel()
	program := filepath.Join(t.TempDir(), "tailscale")
	if err := os.WriteFile(program, []byte("#!/bin/sh\necho '{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"a.ts.net.\"}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := &webWays{}
	for _, want := range [][]string{{wayHere, wayNetwork, wayAddress, wayTailscale}, {wayTailscale, wayHere, wayNetwork, wayAddress}} {
		choices, items := w.choices(t.Context(), webWay{})
		for i, c := range choices {
			if c.Value != want[i] || items[i].Label != c.Name || items[i].Start != (i == 0 && c.Value == wayTailscale) {
				t.Errorf("choice %d is %+v, want %s", i, items[i], want[i])
			}
		}
		w.tailscale = web.FindTailscale(func(string) (string, error) { return program, nil }, os.Environ())
	}
}

// Each way is settled with what this computer has, and kept for the next time.
func TestTheWaysToOpenKode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	program := filepath.Join(dir, "tailscale")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ncat \"$0.says\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	says := func(state string) {
		if err := os.WriteFile(program+".says", []byte(`{"BackendState":"`+state+`","Self":{"DNSName":"macbook.tail1234.ts.net."}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("web:\n  allow_private: true # for the wiki\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	here := webWay{listen: web.DefaultListen}
	w := &webWays{path: path, addresses: func() []netAddress { return []netAddress{{"10.0.0.7", "wg0"}} }}
	if _, ok, err := w.settle(t.Context(), wayTailscale, here); ok || err == nil || !strings.Contains(err.Error(), "tailscale.com/download") {
		t.Errorf("without Tailscale: %v, %v", ok, err)
	}
	w.tailscale = web.FindTailscale(func(string) (string, error) { return program, nil }, os.Environ())
	says("Stopped")
	if _, ok, err := w.settle(t.Context(), wayTailscale, here); ok || err == nil {
		t.Errorf("a Tailscale that is off: %v, %v", ok, err)
	}
	if says, ready := w.found(t.Context()); ready || says != "on this computer, but not ready" {
		t.Errorf("and it is %v: %q", ready, says)
	}
	says("Running")
	if says, ready := w.found(t.Context()); !ready || says != "https://macbook.tail1234.ts.net (found)" {
		t.Errorf("it is %v: %q", ready, says)
	}
	for name, want := range map[string]webWay{wayTailscale: {tailscale: true}, wayHere: here, wayNetwork: {listen: "10.0.0.7:7717"}} {
		way, ok, err := w.settle(t.Context(), name, here)
		if err != nil || !ok || way != want || way.name() != name {
			t.Errorf("%s: %+v, %v, %v", name, way, ok, err)
		}
		if saved, err := w.save(way); err != nil || !saved {
			t.Errorf("%s is saved: %v, %v", name, saved, err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(path))
		if err != nil || wayOf(cfg.Web) != want || !cfg.Web.AllowPrivate {
			t.Errorf("%s: the file has %+v, %v", name, cfg.Web, err)
		}
	}
	w.addresses = func() []netAddress { return nil }
	if _, ok, err := w.settle(t.Context(), wayNetwork, here); ok || err == nil {
		t.Errorf("without a network: %v, %v", ok, err)
	}
	w.path = filepath.Join(dir, "none.yaml")
	if saved, err := w.save(here); saved || err != nil {
		t.Errorf("without a config file: %v, %v", saved, err)
	}
	if got := (webWay{url: "https://kode.example.com"}).name(); got != wayAddress {
		t.Errorf("an address of the user is %q", got)
	}
}

// Tailscale is for the devices of the user alone, which an address of a network beside it would
// undo. It does not matter where the two come from.
func TestTailscaleGoesWithNoOtherAddress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		listen, url string
		tailscale   bool
		leaveOut    string // "" when it goes together
	}{
		{tailscale: true},
		{tailscale: true, listen: web.DefaultListen},
		{tailscale: true, listen: "localhost:8000"},
		{tailscale: true, listen: "[::1]:8000"},
		{tailscale: true, listen: "10.0.0.7:7717", leaveOut: "web.listen"},
		{tailscale: true, listen: "100.101.102.103:7717", leaveOut: "web.listen"},
		{tailscale: true, url: "https://kode.example.com", leaveOut: "web.url"},
		{tailscale: true, url: "https://kode.example.com", listen: "10.0.0.7:7717", leaveOut: "web.url"},
		{listen: "10.0.0.7:7717"},
		{listen: "10.0.0.7:7717", url: "https://kode.example.com"}, // the proxy is another machine
		{url: "https://kode.example.com"},
		{},
	} {
		args := []string{"web"}
		if tc.tailscale {
			args = append(args, "--tailscale")
		}
		if tc.listen != "" {
			args = append(args, "--listen", tc.listen)
		}
		if tc.url != "" {
			args = append(args, "--url", tc.url)
		}
		_, _, fromFlags := parseWebCommand(args)
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("web:\n  search: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveWebWay(path, tc.listen, tc.url, tc.tailscale); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(path))
		if err != nil {
			t.Fatal(err)
		}
		for from, err := range map[string]error{"the flags": fromFlags, "the config": wayOf(cfg.Web).check()} {
			if (err != nil) != (tc.leaveOut != "") || err != nil && !strings.Contains(err.Error(), tc.leaveOut) {
				t.Errorf("%v from %s: %v", args, from, err)
			}
		}
		if tc.leaveOut != "" {
			w := &webTerminal{ways: &webWays{}}
			if err := w.open(t.Context(), wayOf(cfg.Web)); err == nil || !strings.Contains(err.Error(), tc.leaveOut) {
				t.Errorf("%v is opened: %v", args, err)
			}
		}
	}
}

func TestWhatIsSaidOfAnAddressWithoutHTTPS(t *testing.T) {
	t.Parallel()
	w := &webTerminal{out: io.Discard, styles: ui.NewStyles(true)}
	for way, want := range map[webWay]bool{
		{listen: "10.0.0.7:7717"}:                               true,
		{listen: "10.0.0.7:7717", url: "https://127.0.0.1:1"}:   true,
		{listen: web.DefaultListen, url: "https://127.0.0.1:1"}: false,
		{listen: "127.0.0.1:8000"}:                              false,
		{listen: "127.0.0.1:8000", tailscale: true}:             false,
	} {
		server, err := web.New(web.Options{Listen: way.listen, Client: httpclient.New(), Sessions: &webSessions{}})
		if err != nil {
			t.Fatal(err)
		}
		if said := strings.Join(w.about(t.Context(), way, server, way.listen), "\n"); strings.Contains(said, "read along") != want {
			t.Errorf("%+v: it says %q", way, said)
		}
	}
}
