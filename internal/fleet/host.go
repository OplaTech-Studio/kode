package fleet

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	helloTimeout = 5 * time.Second
	// maxSocketPath is what macOS takes, less the terminating zero.
	maxSocketPath   = 103
	socketDirPrefix = "kfl-"
	// maxUnsent is how far an attached terminal may fall behind.
	maxUnsent = 8 << 20
)

// HostEvents tell a session what happens at its socket, one at a time.
type HostEvents struct {
	// Attached runs when a terminal shows the session from now on: everything has
	// to be drawn again.
	Attached func(by string)
	Resized  func()
	Detached func()
	// Stop is the wish that the session ends, Look that it reads its inbox, and
	// Yield that its process ends between two steps for another one to go on. Interrupt
	// ends the turn under way, as Ctrl+C does.
	Stop, Look, Yield, Interrupt func()
	// SetMode is the permission mode that the user has chosen in another place.
	SetMode func(mode string)
	// SetModel is the model that they have chosen there. The error is for them.
	SetModel func(name string) error
}

// Host is the socket of a running session.
type Host struct {
	Path, Key string
	Feed      *Feed // the conversation, for those that watch it

	term    *Terminal
	events  HostEvents
	ln      net.Listener
	tempDir string          // removed with the host, "" when the socket is in dir
	session context.Context // ends when the session begins to
	life    context.Context // ends with Close
	end     context.CancelFunc

	mu    sync.Mutex
	shown *outbox // of the attached terminal
	by    string  // that terminal and pid, the process that shows it
	pid   int
	calls sync.Mutex // held while an event runs

	watches atomic.Int32 // see Watched
}

// Watched reports whether somebody hears of the feed now.
func (h *Host) Watched() bool { return h.watches.Load() > 0 }

// Listen opens the socket of the session that ctx ends, in dir when a socket can have so long a
// path. A path does not say who may connect: a command in a sandbox runs as the
// same user, so a client also has to know the key, which only the registry has.
func Listen(ctx context.Context, dir string, term *Terminal, events HostEvents) (*Host, error) {
	life, end := context.WithCancel(context.WithoutCancel(ctx))
	h := &Host{session: ctx, life: life, end: end, Path: filepath.Join(dir, "s"), Key: rand.Text(), Feed: NewFeed(), term: term, events: events}
	if len(h.Path) > maxSocketPath {
		temp, err := os.MkdirTemp("", socketDirPrefix+"*") // 0700
		if err != nil {
			return nil, fmt.Errorf("create socket directory: %w", err)
		}
		h.tempDir, h.Path = temp, filepath.Join(temp, "s")
	}
	_ = os.Remove(h.Path) // of an earlier process, as this one has the lease
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", h.Path)
	if err != nil {
		h.Close()
		return nil, fmt.Errorf("open session socket: %w", err)
	}
	h.ln = ln
	if err := os.Chmod(h.Path, 0o600); err != nil {
		h.Close()
		return nil, fmt.Errorf("protect session socket: %w", err)
	}
	return h, nil
}

// removeSocket removes the socket of a process that was killed, if it had to make a
// directory for it. The others are where the next one is.
func removeSocket(path string) {
	if dir := filepath.Dir(path); strings.HasPrefix(filepath.Base(dir), socketDirPrefix) {
		_ = os.Remove(path)
		_ = os.Remove(dir)
	}
}

// Close lets the attached terminal go and removes the socket.
func (h *Host) Close() {
	h.end()
	if out := h.letGo("the session has ended"); out != nil {
		select {
		case <-out.sent:
		case <-time.After(time.Second): // a terminal that hangs
		}
	}
	if h.ln != nil {
		_ = h.ln.Close()
	}
	if h.tempDir != "" {
		_ = os.RemoveAll(h.tempDir)
	}
}

// Serve answers clients until the host is closed.
func (h *Host) Serve() {
	defer crash.Recover()
	for {
		conn, err := h.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond) // out of descriptors, say
			continue
		}
		go func() {
			defer crash.Recover()
			defer func() { _ = conn.Close() }()
			h.answer(conn)
		}()
	}
}

// Detach lets the attached terminal go, if there is one, and tells its user why.
func (h *Host) Detach(why string) { h.letGo(why) }

func (h *Host) letGo(why string) *outbox {
	h.mu.Lock()
	out := h.shown
	h.mu.Unlock()
	if out != nil {
		h.term.show(nil)
		out.finish(frameLeave, []byte(why))
	}
	return out
}

func (h *Host) run(event func()) {
	h.calls.Lock()
	defer h.calls.Unlock()
	event()
}

func (h *Host) answer(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(helloTimeout))
	var hi hello
	if err := readFirst(conn, frameHello, &hi); err != nil {
		return
	}
	refuse := func(why string) { _ = writeJSONFrame(conn, frameReply, reply{Version: protocolVersion, Error: why}) }
	if subtle.ConstantTimeCompare([]byte(hi.Key), []byte(h.Key)) != 1 {
		refuse("wrong key")
		return
	}
	if hi.Version != protocolVersion {
		refuse("it runs in another version of kode; kode respawn restarts it in this one")
		return
	}
	event, err := h.events.Look, error(nil)
	switch hi.Ask {
	case askAttach:
		h.attach(conn, hi, refuse)
		return
	case askWatch:
		h.watch(conn)
		return
	case askQuestion:
		raw := h.Feed.Asks()
		if len(raw) == 0 {
			raw = wholeFrame
		}
		_ = writeJSONFrame(conn, frameReply, reply{Version: protocolVersion})
		_ = writeFrame(conn, frameEvent, raw)
		return
	case askStop:
		event = h.events.Stop
	case askInterrupt:
		event = h.events.Interrupt
	case askMode:
		event = func() { h.events.SetMode(hi.Name) }
	case askModel:
		event = func() { err = h.events.SetModel(hi.Name) }
	case askYield:
		event = h.events.Yield
	case askLook:
		if h.session.Err() != nil {
			return // no answer: what came into the inbox by now is for the next process
		}
	default:
		refuse(unknownAsk + strings.ToValidUTF8(hi.Ask, "?"))
		return
	}
	if h.run(event); err != nil {
		refuse(err.Error())
		return
	}
	_ = writeJSONFrame(conn, frameReply, reply{Version: protocolVersion})
}

func (h *Host) attach(conn net.Conn, hi hello, refuse func(string)) {
	out := newOutbox(conn)
	h.mu.Lock()
	if h.shown != nil {
		by, pid := h.by, h.pid
		h.mu.Unlock()
		refuse(fmt.Sprintf("it is open in %s: press ← in its empty input box there, or kill %d if that terminal hangs or is gone; the session goes on either way", by, pid))
		return
	}
	by := fmt.Sprintf("%s (process %d)", hi.Name, hi.PID)
	h.shown, h.by, h.pid = out, by, hi.PID
	h.mu.Unlock()
	_ = conn.SetDeadline(time.Time{})
	out.add(frameReply, []byte(encode(reply{Version: protocolVersion})))
	h.term.resize(hi.size)
	h.term.show(out)
	go out.send()
	h.run(func() { h.events.Attached(by) })

	for {
		kind, body, err := readFrame(conn)
		if err != nil {
			break
		}
		switch kind {
		case frameInput:
			h.term.feed(body)
		case frameResize:
			var to size
			if json.Unmarshal(body, &to) == nil {
				h.term.resize(to)
				h.run(h.events.Resized)
			}
		}
	}
	h.term.show(nil)
	out.stop()
	h.mu.Lock()
	h.shown, h.by, h.pid = nil, "", 0
	h.mu.Unlock()
	h.run(h.events.Detached)
}

// outbox sends frames to a client from a goroutine of its own, so that nothing
// in the session waits for the client.
type outbox struct {
	conn net.Conn
	mu   sync.Mutex
	more sync.Cond
	buf  []byte
	// last is set once nothing may follow what is in buf; dead once the client
	// is gone.
	last, dead bool
	sent       chan struct{} // closed once nothing is sent any more
}

func newOutbox(conn net.Conn) *outbox {
	o := &outbox{conn: conn, sent: make(chan struct{})}
	o.more.L = &o.mu
	return o
}

type byteWriter struct{ buf *[]byte }

func (w byteWriter) Write(p []byte) (int, error) {
	*w.buf = append(*w.buf, p...)
	return len(p), nil
}

func (o *outbox) add(kind frameKind, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.addLocked(kind, body)
}

func (o *outbox) addLocked(kind frameKind, body []byte) {
	if o.last || o.dead {
		return
	}
	if len(o.buf)+len(body) > maxUnsent {
		// The terminal hangs. The session goes on without it, and attaching again
		// draws everything.
		o.dead = true
		_ = o.conn.Close()
		o.more.Broadcast()
		return
	}
	for {
		part := body[:min(len(body), maxFrame)]
		_ = writeFrame(byteWriter{&o.buf}, kind, part) // to memory
		if body = body[len(part):]; len(body) == 0 {
			break
		}
	}
	o.more.Broadcast()
}

// finish sends a last frame and then closes the connection.
func (o *outbox) finish(kind frameKind, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.addLocked(kind, body)
	o.last = true
	o.more.Broadcast()
}

func (o *outbox) stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dead = true
	o.more.Broadcast()
}

func (o *outbox) send() {
	defer crash.Recover()
	defer close(o.sent)
	defer func() { _ = o.conn.Close() }()
	for {
		o.mu.Lock()
		for len(o.buf) == 0 && !o.last && !o.dead {
			o.more.Wait()
		}
		buf := o.buf
		o.buf = nil
		done := o.dead || len(buf) == 0
		o.mu.Unlock()
		if done {
			return
		}
		if _, err := o.conn.Write(buf); err != nil {
			o.stop()
			return
		}
	}
}
