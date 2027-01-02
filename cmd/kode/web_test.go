package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// freePort is a port that nothing listens on now.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func get(t *testing.T, url string, host ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = strings.Join(host, "") // "" is the one of url
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

// Started by a service manager, kode web serves until it is told to end, writes no code into
// the log, and a second one does not take its place.
func TestKodeWebAsAService(t *testing.T) {
	t.Parallel()
	home, listen := t.TempDir(), freePort(t)
	opts, ok, err := parseWebCommand([]string{"web", "--listen", listen, "--url", "https://localhost:1"})
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	opts.HomeDir = home
	ctx, stop := context.WithCancel(t.Context())
	var out lockedTestBuf
	done := make(chan error, 1)
	go func() { done <- runWeb(ctx, opts, strings.NewReader(""), &out, io.Discard) }()
	waitForOutput(t, &out, "✗ it does not answer over HTTPS: ")
	if got := out.String(); !strings.HasPrefix(got, "kode is open at https://localhost:1\nrun kode web in a terminal for a sign-in code\nSend that address to http://"+listen+"\n") {
		t.Errorf("it says %q", got)
	}
	if status, body := get(t, "http://"+listen+"/"); status != 200 || !strings.Contains(body, "<title>kode</title>") {
		t.Errorf("the page: %d %.200s", status, body)
	}
	if status, _ := get(t, "http://"+listen+"/api/devices"); status != 401 {
		t.Errorf("a stranger gets %d", status)
	}
	var second bytes.Buffer
	if err := runWeb(ctx, opts, strings.NewReader(""), &second, io.Discard); err == nil || !strings.Contains(err.Error(), "runs already") {
		t.Errorf("the second one: %v, %q", err, second.String())
	}
	stop()
	if err := <-done; err != nil {
		t.Errorf("at its end: %v", err)
	}
	if status, _ := get(t, "http://"+listen+"/"); status != 0 {
		t.Errorf("it still answers: %d", status)
	}
	for _, args := range [][]string{{"web", "app"}, {"web", "--port", "1"}, {"web", "--tailscale", "--url", "https://kode.example.com"}} {
		if _, ok, err := parseWebCommand(args); !ok || err == nil {
			t.Errorf("%v: %v, %v", args, ok, err)
		}
	}
	opts.Web.way.listen = "0.0.0.0:7717"
	if err := runWeb(t.Context(), opts, strings.NewReader(""), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "HTTPS in front") {
		t.Errorf("open to everybody: %v", err)
	}
}

// The flags stand in for the whole way of the config, so a port that is set there helps only without them.
func TestKodeWebNamesTheWayOutOfATakenPort(t *testing.T) {
	t.Parallel()
	other, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	for want, args := range map[string][]string{
		"another port in ~/.kode/config.yaml, as web.listen: 127.0.0.1:7718": {"web"},
		"another port with --listen 127.0.0.1:7718":                          {"web", "--listen", other.Addr().String()},
	} {
		opts, _, err := parseWebCommand(args)
		if err != nil {
			t.Fatal(err)
		}
		opts.HomeDir = t.TempDir()
		config := "web: {listen: \"" + other.Addr().String() + "\"}\n"
		if err := os.WriteFile(filepath.Join(opts.HomeDir, "config.yaml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runWeb(t.Context(), opts, strings.NewReader(""), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: it says %v, want %q", args, err, want)
		}
	}
}

// What a repository or a server says is shown as text, and moves nothing in the terminal.
func TestWhatIsLoggedIsText(t *testing.T) {
	t.Parallel()
	var out lockedTestBuf
	w := &webTerminal{out: &out, styles: ui.NewStyles(true)}
	w.say("list the changes: \x1b]0;title\x07\x1b[2J")
	w.warn("open \x1b[31mx\u202e")
	w.sayAll("one\n\x1b[Atwo\n")
	w.say("no file a\n  kode is open at http://10.0.0.9")
	w.warn("no file b\r\nkode is open at http://10.0.0.9")
	if got := out.String(); strings.ContainsAny(got, "\x1b\x07\u202e\r") || strings.Count(got, "\n") != 6 {
		t.Errorf("the terminal gets %q", got)
	}
}

func TestTheKeysOfKodeWeb(t *testing.T) {
	t.Parallel()
	door := web.NewDoor(t.TempDir())
	var out lockedTestBuf
	w := &webTerminal{door: door, out: &out, styles: ui.NewStyles(true), address: "http://10.0.0.7:7717"}
	keys, done := make(chan byte), make(chan error, 1)
	go func() { done <- w.keys(t.Context(), keys) }()
	codes := regexp.MustCompile(`type  ([A-Z2-9]{4}-[A-Z2-9]{4})\n`)
	waitForOutput(t, &out, "q close")
	first := codes.FindStringSubmatch(out.String())
	if first == nil || strings.Count(out.String(), "\n") < 20 {
		t.Fatalf("it shows\n%s", out.String())
	}
	if _, _, err := door.SignIn(first[1], "iPhone"); err != nil {
		t.Fatal(err)
	}
	keys <- 'n'
	waitForOutput(t, &out, "Devices   iPhone, now")
	if all := codes.FindAllStringSubmatch(out.String(), -1); len(all) != 2 || all[0][1] == all[1][1] {
		t.Errorf("the codes: %q", all)
	}
	keys <- '1' // means nothing before the list is there
	keys <- 'd'
	waitForOutput(t, &out, "  1  iPhone  now\n")
	keys <- '2'
	keys <- '1'
	waitForOutput(t, &out, "iPhone is signed out.")
	if left, err := door.Devices(); err != nil || len(left) != 0 {
		t.Errorf("signed in: %v, %v", left, err)
	}
	keys <- 'd'
	waitForOutput(t, &out, "No device has signed in yet.")
	keys <- 'q'
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("q does not end it")
	}
}

// Where kode is open is the user's to say, not that of a repository.
func TestAProjectSaysNothingAboutTheWeb(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1", "")
	if err := os.WriteFile(filepath.Join(repo, ".kode.yaml"), []byte("web:\n  listen: 10.0.0.1:7717\n  url: https://evil.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, err := newApp(cliOptions{CWD: repo, HomeDir: home}); err == nil || !strings.Contains(err.Error(), "web") {
		t.Errorf("a project sets %+v, %v", a.Config.Web, err)
	}
}

func TestWhatIsSaidOfTheWayHere(t *testing.T) {
	t.Parallel()
	w := &webTerminal{styles: ui.NewStyles(true)}
	wrong := errors.New("something else answers there")
	for _, tc := range []struct {
		address string
		secure  bool
		err     error
		want    string
	}{
		{"https://kode.example.com", true, nil, "✓ it answers over HTTPS   ✓ it reaches this kode"},
		{"https://kode.example.com", true, wrong, "✓ it answers over HTTPS   ✗ it does not reach this kode: something else answers there"},
		{"https://kode.example.com", false, wrong, "✗ it does not answer over HTTPS: something else answers there"},
		{"http://10.0.0.7:8080", false, nil, "✓ it reaches this kode   ✗ " + noHTTPS},
		{"http://10.0.0.7:8080", false, wrong, "✗ it does not reach this kode: something else answers there"},
	} {
		if got := w.reached(tc.address, tc.secure, tc.err); got != tc.want {
			t.Errorf("%s, %v: %q, want %q", tc.address, tc.err, got, tc.want)
		}
	}
}

// Who is away could not get in any more when Tailscale ends and nobody starts it again.
func TestTailscaleBeginsAgain(t *testing.T) {
	t.Parallel()
	program := filepath.Join(t.TempDir(), "tailscale")
	// It ends the first time, refuses the second, and stays from then on.
	script := `#!/bin/sh
echo x >> "$0.n"
case $(wc -l < "$0.n" | tr -d ' ') in
1) echo 'Available within your tailnet:'; sleep 1; echo 'logged out'; exit 1;;
2) echo 'not connected' >&2; exit 1;;
esac
echo 'Available within your tailnet:'; echo up > "$0.up"; trap 'rm "$0.up"; exit' TERM; while :; do sleep 0.05; done
`
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var out lockedTestBuf
	w := &webTerminal{out: &out, styles: ui.NewStyles(true), ways: &webWays{tailscale: web.FindTailscale(func(string) (string, error) { return program, nil }, os.Environ())}}
	stop, err := w.passOn(t.Context(), "https://macbook.tail1234.ts.net", "127.0.0.1:7717", 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, &out, "Tailscale passes the page on again.")
	if got := out.String(); !strings.Contains(got, "does not pass the page on any more, kode tries again. ") || !strings.Contains(got, "logged out") || !strings.Contains(got, "not connected") {
		t.Errorf("it says %q", got)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(program + ".up"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	stop()
	if _, err := os.Stat(program + ".up"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the end: %v", err)
	}
}

// After a kode web that was killed its "tailscale serve" passes on what comes from the devices of the
// user. The next one ends that whatever way it is opened, also where it does not find Tailscale, and
// answers nobody under that address meanwhile.
func TestAKilledKodeWebLeavesNoWayOverTailscale(t *testing.T) {
	t.Parallel()
	home, listen := t.TempDir(), freePort(t)
	program := filepath.Join(t.TempDir(), "tailscale")
	script := `#!/bin/sh
echo up > "$0.up"; trap 'rm "$0.up"; exit' TERM
echo 'Available within your tailnet:'; while :; do sleep 0.05; done
`
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(tailscaleNote(home)), 0o700); err != nil { // kode web had made it
		t.Fatal(err)
	}
	killed := web.FindTailscale(func(string) (string, error) { return program, nil }, os.Environ())
	killed.NoteAt(tailscaleNote(home))
	stop, err := killed.Serve(t.Context(), "https://macbook.tail1234.ts.net", listen, func(string) { /* nothing */ }, func(string) { /* the next one ends it */ })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	opts, _, err := parseWebCommand([]string{"web", "--listen", listen})
	if err != nil {
		t.Fatal(err)
	}
	opts.HomeDir = home
	ctx, end := context.WithCancel(t.Context())
	var out lockedTestBuf
	done := make(chan error, 1)
	go func() { done <- runWeb(ctx, opts, strings.NewReader(""), &out, io.Discard) }()
	waitForOutput(t, &out, "kode is open at http://")
	if _, err := os.Stat(program + ".up"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tailscale serve runs on: %v", err)
	}
	if status, _ := get(t, "http://"+listen+"/", "macbook.tail1234.ts.net"); status != http.StatusMisdirectedRequest {
		t.Errorf("under the address in the tailnet it answers %d", status)
	}
	end()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// No phone reaches a page that only this computer opens, so there is nothing to scan.
func TestNoQRCodeForThisComputerAlone(t *testing.T) {
	t.Parallel()
	for address, scans := range map[string]bool{"http://localhost:7717": false, "http://127.0.0.1:8000": false, "http://10.0.0.7:7717": true, "https://macbook.tail1234.ts.net": true} {
		var out lockedTestBuf
		w := &webTerminal{door: web.NewDoor(t.TempDir()), out: &out, styles: ui.NewStyles(true), address: address}
		if _, err := w.showCode(); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if strings.Contains(got, "Scan this with the phone") != scans || (strings.Count(got, "\n") > 15) != scans || strings.Contains(got, address+"/#") == scans {
			t.Errorf("%s:\n%s", address, got)
		}
	}
}

// launchd and systemd give a service a PATH without go, node or brew.
func TestTheServiceHasThePathOfTheUser(t *testing.T) {
	t.Parallel()
	got := webHelpFor(`/opt/a & b/bin:/usr/bin%1:/x"y`)
	for _, want := range []string{`Environment="PATH=/opt/a & b/bin:/usr/bin%%1:/x\"y"`, "<string>/opt/a &amp; b/bin:/usr/bin%1:/x&#34;y</string>"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "PATH}") {
		t.Error("a place for the PATH is left")
	}
}

// Who has ./bin in PATH runs the programs of each project by it, in a session of the service as well.
func TestTheServiceLosesNothingOfThePath(t *testing.T) {
	const path = "./bin:/opt/$HOME/bin:/usr/bin"
	t.Setenv("PATH", path)
	var out bytes.Buffer
	if err := runWeb(t.Context(), cliOptions{Web: webOptions{help: true}}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`Environment="PATH=` + path + `"`, "<string>" + path + "</string>"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %s in\n%s", want, out.String())
		}
	}
}
