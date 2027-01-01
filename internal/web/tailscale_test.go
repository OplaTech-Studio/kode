package web

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// standIn is a program that answers as Tailscale does. serve says before what it prints first,
// and stays until it is killed.
func standIn(t *testing.T, status, serving, serve string) (ts *Tailscale, ran func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\ncase \"$*\" in\n" +
		"'status --json') cat <<'END'\n" + status + "\nEND\n;;\n" +
		"'serve status --json') cat <<'END'\n" + serving + "\nEND\n;;\n" +
		"*) " + serve + ";;\nesac\n"
	path := filepath.Join(dir, "tailscale")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ts = FindTailscale(func(name string) (string, error) {
		if name != "tailscale" {
			return "", errors.New("not here")
		}
		return path, nil
	}, os.Environ())
	return ts, func() string { raw, _ := os.ReadFile(log); return string(raw) }
}

const (
	connected = `{"BackendState":"Running","Self":{"DNSName":"macbook.tail1234.ts.net."}}`
	serves    = `echo; echo 'Available within your tailnet:'; echo 'https://macbook.tail1234.ts.net/'; echo 'gone' > "$0.up"; trap 'rm "$0.up"; exit' TERM; while :; do sleep 0.05; done`
)

func TestTheAddressThatTailscaleGives(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ status, serving, want, says string }{
		"nothing is served":    {status: connected, serving: `{}`, want: "https://macbook.tail1234.ts.net"},
		"the port is taken":    {status: connected, serving: `{"TCP":{"443":{"HTTPS":true}}}`, want: "https://macbook.tail1234.ts.net:8443"},
		"by another program":   {status: connected, serving: `{"Foreground":{"x":{"TCP":{"443":{"HTTPS":true},"8443":{"HTTPS":true}}}}}`, want: "https://macbook.tail1234.ts.net:10000"},
		"all ports are taken":  {status: connected, serving: `{"TCP":{"443":{},"8443":{},"10000":{}}}`, says: "all of the ports"},
		"it is not connected":  {status: `{"BackendState":"NeedsLogin","Self":{"DNSName":""}}`, says: "sign in"},
		"it has no name":       {status: `{"BackendState":"Running","Self":{}}`, says: "MagicDNS"},
		"it says what is none": {status: `failed to connect`, says: "tailscale status --json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts, _ := standIn(t, tc.status, tc.serving, "exit 1")
			got, err := ts.Address(t.Context())
			if got != tc.want || (err == nil) != (tc.says == "") || err != nil && !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%q, %v; want %q, %q", got, err, tc.want, tc.says)
			}
		})
	}
	if FindTailscale(func(string) (string, error) { return "", errors.New("no") }, nil) != nil {
		t.Error("found where there is none")
	}
}

// It serves in the foreground, for the devices of the user alone, and nothing of it stays.
func TestTailscaleServesWhileKodeIsOpen(t *testing.T) {
	t.Parallel()
	ts, ran := standIn(t, connected, `{}`, `echo 'To enable HTTPS, visit: https://login.example.com/x'; `+serves)
	var said, lost []string
	stop, err := ts.Serve(t.Context(), "https://macbook.tail1234.ts.net:8443", "127.0.0.1:7717", func(line string) { said = append(said, line) }, func(line string) { lost = append(lost, line) })
	if err != nil {
		t.Fatal(err)
	}
	if ran() != "serve --https=8443 http://127.0.0.1:7717\n" || len(said) != 1 || !strings.Contains(said[0], "visit: https://login.example.com/x") {
		t.Errorf("ran %q; it said %q", ran(), said)
	}
	up := ts.path + ".up"
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(up); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	stop()
	if _, err := os.Stat(up); !errors.Is(err, os.ErrNotExist) || len(lost) != 0 {
		t.Errorf("after the end: %v, %q", err, lost)
	}
}

// A kode web that was killed leaves the program running. The next one ends it, and nothing that
// only has its number.
func TestWhatAKilledKodeLeaves(t *testing.T) {
	t.Parallel()
	ts, _ := standIn(t, connected, `{}`, serves)
	note, up := filepath.Join(t.TempDir(), "tailscale.json"), ts.path+".up"
	ts.NoteAt(note)
	EndLeft(note) // nothing is there yet
	stop, err := ts.Serve(t.Context(), "https://macbook.tail1234.ts.net", "127.0.0.1:7717", func(string) { /* nothing */ }, func(string) { /* it is ended on purpose */ })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	runs := func() bool { _, err := os.Stat(up); return err == nil }
	for deadline := time.Now().Add(5 * time.Second); !runs(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it does not run")
		}
	}
	var left servingProcess
	if err := readState(note, &left); err != nil || left.PID == 0 || left.Started == "" {
		t.Fatalf("the note: %+v, %v", left, err)
	}
	if err := writeState(note, servingProcess{PID: left.PID, Started: "another day"}); err != nil {
		t.Fatal(err)
	}
	if EndLeft(note); !runs() {
		t.Error("another process with the same number is ended")
	}
	if err := writeState(note, left); err != nil {
		t.Fatal(err)
	}
	if EndLeft(note); runs() {
		t.Error("it still runs")
	}
	if _, err := os.Stat(note); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the note is there yet: %v", err)
	}
}

// What a program writes comes in pieces.
func TestTailscaleSpeaksInPieces(t *testing.T) {
	t.Parallel()
	ts, _ := standIn(t, connected, `{}`, `printf 'To enable '; sleep 0.3; echo 'HTTPS, visit: x'; printf 'Available within your tail'; sleep 0.3; echo 'net:'; while :; do sleep 0.05; done`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var said []string
	stop, err := ts.Serve(ctx, "https://macbook.tail1234.ts.net", "127.0.0.1:7717", func(line string) { said = append(said, line) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if len(said) != 1 || said[0] != "To enable HTTPS, visit: x" {
		t.Errorf("it said %q", said)
	}
}

func TestTailscaleThatDoesNotServe(t *testing.T) {
	t.Parallel()
	ts, _ := standIn(t, connected, `{}`, `echo 'Access denied: serve config denied' >&2; exit 1`)
	if _, err := ts.Serve(t.Context(), "https://macbook.tail1234.ts.net", "127.0.0.1:7717", func(string) { /* it is in the error too */ }, nil); err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Errorf("it says %v", err)
	}
	ts, _ = standIn(t, connected, `{}`, `echo 'Available within your tailnet:'; sleep 0.3; echo 'logged out'; exit 1`)
	lost := make(chan string, 1)
	stop, err := ts.Serve(t.Context(), "https://macbook.tail1234.ts.net", "127.0.0.1:7717", func(string) { /* nothing */ }, func(line string) { lost <- line })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case line := <-lost:
		if !strings.Contains(line, "logged out") {
			t.Errorf("it is lost: %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nobody is told that the address is gone")
	}
}
