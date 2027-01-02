package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// rig is a running session and what happened at its socket.
type rig struct {
	term   *Terminal
	host   *Host
	events chan string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{term: NewTerminal(), events: make(chan string, 20)}
	tell := func(what string) func() { return func() { r.events <- what } }
	h, err := Listen(t.Context(), t.TempDir(), r.term, HostEvents{
		Attached: func(by string) {
			_, _ = io.WriteString(r.term, "[all of it]")
			name, _, _ := strings.Cut(by, " (process ")
			r.events <- "attached " + name
		},
		Resized: tell("resized"), Detached: tell("detached"), Stop: tell("stop"), Look: tell("look"), Yield: tell("yield"), Interrupt: tell("interrupt"), SetMode: func(mode string) { r.events <- "mode " + mode },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.host = h
	go h.Serve()
	t.Cleanup(h.Close)
	return r
}

func (r *rig) want(t *testing.T, event string) {
	t.Helper()
	select {
	case got := <-r.events:
		if got != event {
			t.Errorf("event %q, want %q", got, event)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no event, want %q", event)
	}
}

func (r *rig) session() Session { return Session{socket: r.host.Path, key: r.host.Key} }

// visit is a user at a terminal that shows the session.
type visit struct {
	typed   chan string
	resized chan os.Signal
	mu      sync.Mutex
	seen    bytes.Buffer
	cols    int
	why     string
	err     error
	left    chan struct{}
}

func (v *visit) Write(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seen.Write(p)
}

func (v *visit) waitFor(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		v.mu.Lock()
		seen := strings.Contains(v.seen.String(), text)
		v.mu.Unlock()
		if seen {
			return
		}
	}
	t.Fatalf("the terminal does not show %q: %q", text, v.seen.String())
}

func (r *rig) visit(ctx context.Context, name string) *visit {
	v := &visit{typed: make(chan string), resized: make(chan os.Signal, 1), cols: 90, left: make(chan struct{})}
	go func() {
		defer close(v.left)
		v.why, v.err = Attach(ctx, r.session(), Screen{
			Name: name, Out: v, Resized: v.resized,
			Size: func() (int, int) { v.mu.Lock(); defer v.mu.Unlock(); return v.cols, 25 },
			Read: func(ctx context.Context, p []byte) (int, error) {
				select {
				case s, ok := <-v.typed:
					if !ok {
						return 0, io.EOF
					}
					return copy(p, s), nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			},
		})
	}()
	return v
}

func readTyped(t *testing.T, term *Terminal) string {
	t.Helper()
	buf := make([]byte, 100)
	n, err := term.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func TestATerminalAttachesAndLeaves(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	_, _ = io.WriteString(r.term, "nobody sees this")

	v := r.visit(t.Context(), "ttys001")
	r.want(t, "attached ttys001")
	v.waitFor(t, "[all of it]")
	if cols, rows, _ := r.term.Size(); cols != 90 || rows != 25 {
		t.Errorf("the session draws for %dx%d", cols, rows)
	}
	v.typed <- "hello"
	if got := readTyped(t, r.term); got != "hello" {
		t.Errorf("the session read %q", got)
	}
	v.mu.Lock()
	v.cols = 60
	v.mu.Unlock()
	v.resized <- syscall.SIGWINCH
	r.want(t, "resized")
	if cols, _, _ := r.term.Size(); cols != 60 {
		t.Errorf("the session draws %d columns", cols)
	}

	second := r.visit(t.Context(), "ttys002")
	<-second.left
	if refused, ok := errors.AsType[*RefusedError](second.err); !ok || !strings.HasPrefix(refused.Why, fmt.Sprintf("it is open in ttys001 (process %d): ", os.Getpid())) || !strings.Contains(refused.Why, fmt.Sprint("kill ", os.Getpid())) {
		t.Errorf("a second terminal: %v", second.err)
	}

	_, _ = io.WriteString(r.term, "goodbye")
	r.host.Detach("you left")
	<-v.left
	if v.why != "you left" || v.err != nil {
		t.Errorf("left with %q, %v", v.why, v.err)
	}
	v.waitFor(t, "goodbye")
	if strings.Contains(v.seen.String(), "nobody") {
		t.Error("shows what was drawn before it attached")
	}
	r.want(t, "detached")

	third := r.visit(t.Context(), "ttys003")
	r.want(t, "attached ttys003")
	close(third.typed) // its terminal is gone
	<-third.left
	r.want(t, "detached")
	if third.err != nil {
		t.Error(third.err)
	}
}

func TestTheEndOfTheSessionIsTold(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	v := r.visit(t.Context(), "x")
	r.want(t, "attached x")
	r.host.Close()
	<-v.left
	if v.why != "the session has ended" || v.err != nil {
		t.Errorf("left with %q, %v", v.why, v.err)
	}
	if err := AskToStop(t.Context(), r.session()); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a closed session: %v", err)
	}
	if err := AskToLook(t.Context(), Session{}); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a session that never ran: %v", err)
	}
}

func TestOnlyWhoKnowsTheKeyIsServed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	if info, err := os.Stat(r.host.Path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, %v", info.Mode(), err)
	}
	stranger := r.session()
	stranger.key = "guess"
	if err := AskToStop(t.Context(), stranger); err == nil || err.Error() != "wrong key" {
		t.Errorf("a stranger: %v", err)
	}
	for what, ask := range map[string]func(context.Context, Session) error{"look": AskToLook, "stop": AskToStop, "yield": AskToYield} {
		if err := ask(t.Context(), r.session()); err != nil {
			t.Error(err)
		}
		r.want(t, what)
	}
	select {
	case got := <-r.events:
		t.Errorf("the stranger caused %q", got)
	default:
	}
}

func TestCtrlCIsAKeyOnlyInRawMode(t *testing.T) {
	t.Parallel()
	term := NewTerminal()
	leaveScreen, _ := term.MakeCbreak()
	defer leaveScreen()
	term.feed([]byte("a\x03\x03b"))
	if got := readTyped(t, term); got != "ab" {
		t.Errorf("read %q", got)
	}
	select {
	case <-term.Interrupts():
	default:
		t.Error("ctrl+c did not interrupt")
	}
	leavePrompt, _ := term.MakeRaw()
	term.feed([]byte("c\x03"))
	if got := readTyped(t, term); got != "c\x03" {
		t.Errorf("at a prompt it read %q", got)
	}
	leavePrompt()
	term.feed([]byte("\x03"))
	select {
	case <-term.Interrupts():
	default:
		t.Error("ctrl+c after the prompt did not interrupt")
	}
	term.feed([]byte("old"))
	if n := term.FlushInput(); n != 3 {
		t.Errorf("flushed %d bytes", n)
	}
	term.Close()
	if _, err := term.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a closed terminal: %v", err)
	}
}

// A terminal that stops reading, as one that is suspended, must not hold up the
// session.
func TestASlowTerminalDoesNotHoldUpTheSession(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	conn, err := ask(t.Context(), r.session(), hello{Ask: askAttach, Name: "slow"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	r.want(t, "attached slow")
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := bytes.Repeat([]byte("x"), 1<<20+7)
		for range 2 * maxUnsent >> 20 {
			_, _ = io.Copy(r.term, bytes.NewReader(chunk))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("writing waits for the terminal")
	}
	r.want(t, "detached")
	again := r.visit(t.Context(), "again")
	r.want(t, "attached again")
	again.waitFor(t, "[all of it]")
}

func TestASocketPathThatIsTooLongGoesElsewhere(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := Listen(t.Context(), dir, NewTerminal(), HostEvents{})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(h.Path))
	if err != nil || info.Mode().Perm() != 0o700 || len(h.Path) > maxSocketPath {
		t.Errorf("%s: %v, %v", h.Path, info, err)
	}
	h.Close()
	if _, err := os.Stat(filepath.Dir(h.Path)); !os.IsNotExist(err) {
		t.Errorf("its directory is left: %v", err)
	}
}

func TestFramesAreBounded(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := writeFrame(&buf, frameOutput, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	whole := buf.Bytes()
	if kind, body, err := readFrame(bytes.NewReader(whole)); kind != frameOutput || string(body) != "abc" || err != nil {
		t.Errorf("read %q %q %v", kind, body, err)
	}
	if _, _, err := readFrame(bytes.NewReader(whole[:6])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a cut frame: %v", err)
	}
	if _, _, err := readFrame(strings.NewReader("O\xff\xff\xff\xff")); err == nil {
		t.Error("a frame of 4 GiB was read")
	}
}

// A process that was killed could not remove the directory it made for its socket.
func TestTheNextProcessRemovesTheSocketOfTheOneBefore(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "a1", "one", "do it")
	killed := hold(t, s, "a1")
	h, err := Listen(t.Context(), filepath.Join(t.TempDir(), strings.Repeat("deep", 30)), NewTerminal(), HostEvents{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Up(t.Context(), "a1", Process{PID: 42, Socket: h.Path, Key: h.Key}); err != nil {
		t.Fatal(err)
	}
	killed()
	hold(t, s, "a1")
	if _, err := os.Stat(filepath.Dir(h.Path)); !os.IsNotExist(err) {
		t.Errorf("%s is left: %v", h.Path, err)
	}
	// Any other path is not one that a session made.
	other := filepath.Join(t.TempDir(), "mine")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	removeSocket(other)
	if _, err := os.Stat(other); err != nil {
		t.Error("a file of somebody else is gone")
	}
}

// Two versions of kode can meet when it is replaced while sessions run. Each
// client says what helps, whatever the other side knows about it.
func TestAnotherVersionIsNamed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		theirs int
		says   string
	}{
		"older": {protocolVersion - 1, "kode respawn a1"},
		"newer": {protocolVersion + 1, "start this one again"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, err := os.MkdirTemp("", "kv")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(dir, "s"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					var hi hello
					_ = readFirst(conn, frameHello, &hi)
					_ = writeJSONFrame(conn, frameReply, reply{Version: tc.theirs, Error: "something it says"})
					_ = conn.Close()
				}
			}()
			err = AskToLook(t.Context(), Session{ID: "a1", socket: ln.Addr().String(), key: "key"})
			if _, ok := errors.AsType[*OtherVersionError](err); !ok || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("it says %v, want %q", err, tc.says)
			}
		})
	}
	// The session refuses, too, as an old client would not know better.
	r := newRig(t)
	conn, err := new(net.Dialer).DialContext(t.Context(), "unix", r.host.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var re reply
	if err := errors.Join(writeJSONFrame(conn, frameHello, hello{Version: protocolVersion + 1, Key: r.host.Key, Ask: askStop}), readFirst(conn, frameReply, &re)); err != nil {
		t.Fatal(err)
	}
	if re.Version != protocolVersion || !strings.Contains(re.Error, "kode respawn") {
		t.Errorf("it answers %+v", re)
	}
}

// A session that ends takes nothing from its inbox any more. Whoever has sent something has to hear
// that nobody is there, and starts the next process: an answer would leave the message lying.
func TestASessionThatEndsDoesNotSayThatItIsThere(t *testing.T) {
	t.Parallel()
	ctx, end := context.WithCancel(t.Context())
	h, err := Listen(ctx, t.TempDir(), NewTerminal(), HostEvents{Stop: end, Look: func() { /* there is no inbox */ }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	go h.Serve()
	s := Session{ID: "a1", socket: h.Path, key: h.Key}
	if err := errors.Join(AskToLook(t.Context(), s), AskToStop(t.Context(), s)); err != nil {
		t.Fatal(err)
	}
	if err := AskToLook(t.Context(), s); !errors.Is(err, ErrNotRunning) {
		t.Errorf("it ends, and says to a message: %v", err)
	}
}

// A session of an older kode speaks the same protocol version, and does not know
// requests that came later. Every one of them reports ErrUnknownAsk, while a
// refusal of the session itself stays a RefusedError.
func TestAnOlderSessionRefusesNewRequests(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "ko")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var hi hello
			if readFirst(conn, frameHello, &hi) == nil {
				var re reply
				re.Version = protocolVersion
				switch {
				case hi.Key != "key":
					re.Error = "wrong key"
				case hi.Ask == askLook:
				case hi.Ask == askModel && hi.Name == "bad":
					re.Error = "no model named bad"
				default:
					re.Error = unknownAsk + hi.Ask
				}
				_ = writeJSONFrame(conn, frameReply, re)
			}
			_ = conn.Close()
		}
	}()
	s := Session{ID: "a1", socket: ln.Addr().String(), key: "key"}
	if err := AskToLook(t.Context(), s); err != nil {
		t.Errorf("look: %v", err)
	}
	for name, err := range map[string]error{
		"interrupt": AskToInterrupt(t.Context(), s),
		"mode":      AskToSetMode(t.Context(), s, "plan"),
		"model":     AskToSetModel(t.Context(), s, "other"),
		"watch":     Watch(t.Context(), s, NewFeed(), func() {}),
	} {
		if !errors.Is(err, ErrUnknownAsk) {
			t.Errorf("%s: got %v, want ErrUnknownAsk", name, err)
		}
	}
	if refused, ok := errors.AsType[*RefusedError](AskToSetModel(t.Context(), s, "bad")); !ok || refused.Why != "no model named bad" {
		t.Errorf("a model refusal: %v", refused)
	}
}
