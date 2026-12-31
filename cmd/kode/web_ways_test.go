package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/web"
)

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
