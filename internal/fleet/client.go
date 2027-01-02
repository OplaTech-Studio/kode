package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// ErrNotRunning is returned for a session whose process cannot be reached.
var ErrNotRunning = errors.New("the session does not run")

// RefusedError is why a session did not do what it was asked.
type RefusedError struct{ Why string }

func (e *RefusedError) Error() string { return e.Why }

// OtherVersionError is returned for a session that runs in a kode which speaks
// another protocol, as after kode was replaced while the session ran.
type OtherVersionError struct {
	ID    string
	Newer bool // than this one
}

func (e *OtherVersionError) Error() string {
	if e.Newer {
		return "session " + e.ID + " runs in a newer kode than this one: leave and start this one again"
	}
	return "session " + e.ID + " runs in an older kode: kode respawn " + e.ID + " starts it in this one, and it goes on with what it does"
}

// ask connects to a session and asks one thing of it.
func ask(ctx context.Context, s Session, hi hello) (net.Conn, error) {
	if s.socket == "" {
		return nil, ErrNotRunning
	}
	d := net.Dialer{Timeout: helloTimeout}
	conn, err := d.DialContext(ctx, "unix", s.socket)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	hi.Version, hi.Key = protocolVersion, s.key
	_ = conn.SetDeadline(time.Now().Add(helloTimeout))
	var re reply
	if err := errors.Join(writeJSONFrame(conn, frameHello, hi), readFirst(conn, frameReply, &re)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	if re.Version != protocolVersion {
		_ = conn.Close()
		return nil, &OtherVersionError{ID: s.ID, Newer: re.Version > protocolVersion}
	}
	if re.Error != "" {
		_ = conn.Close()
		if re.Error == unknownAsk+hi.Ask {
			return nil, ErrUnknownAsk
		}
		return nil, &RefusedError{Why: re.Error}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// AskToStop asks the process of s to save and end.
func AskToStop(ctx context.Context, s Session) error { return askOnce(ctx, s, askStop) }

// AskToLook tells the process of s that its inbox has something.
func AskToLook(ctx context.Context, s Session) error { return askOnce(ctx, s, askLook) }

// AskToYield asks the process of s to end between two steps of its turn, which
// another process then goes on with.
func AskToYield(ctx context.Context, s Session) error { return askOnce(ctx, s, askYield) }

// AskToInterrupt asks the process of s to end the turn that it is in. ErrUnknownAsk says that it
// runs in an older kode.
func AskToInterrupt(ctx context.Context, s Session) error { return askOnce(ctx, s, askInterrupt) }

// AskToSetMode gives s the permission mode that the user has chosen for it elsewhere. ErrUnknownAsk
// says that it runs in an older kode.
func AskToSetMode(ctx context.Context, s Session, mode string) error {
	return askFor(ctx, s, hello{Ask: askMode, Name: mode})
}

// AskToSetModel gives s the model that the user has chosen for it elsewhere. A RefusedError says
// why it does not take it, and ErrUnknownAsk that it runs in an older kode.
func AskToSetModel(ctx context.Context, s Session, name string) error {
	return askFor(ctx, s, hello{Ask: askModel, Name: name})
}

// AskQuestion returns what s currently asks the user as JSON, or {} when it asks nothing.
// ErrUnknownAsk says that it runs in an older kode that cannot answer this request.
func AskQuestion(ctx context.Context, s Session) (json.RawMessage, error) {
	conn, err := ask(ctx, s, hello{Ask: askQuestion})
	if err != nil {
		return nil, err
	}
	unhook := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		unhook()
		_ = conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(helloTimeout))
	kind, body, err := readFrame(conn)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	if kind != frameEvent {
		return nil, fmt.Errorf("unexpected frame %q", kind)
	}
	return body, nil
}

// ErrUnknownAsk is returned for a session in an older kode that does not know what it is asked.
var ErrUnknownAsk = errors.New("the session runs in an older kode")

func askOnce(ctx context.Context, s Session, what string) error {
	return askFor(ctx, s, hello{Ask: what})
}

func askFor(ctx context.Context, s Session, hi hello) error {
	conn, err := ask(ctx, s, hi)
	if err != nil {
		return err
	}
	return conn.Close()
}

// Screen is the real terminal that shows a session. It is in raw mode.
type Screen struct {
	// Name tells others where the session is open.
	Name string
	// Read reads what the user types until ctx ends.
	Read    func(ctx context.Context, p []byte) (int, error)
	Out     io.Writer
	Size    func() (cols, rows int)
	Resized <-chan os.Signal // gets a value when Size changed
}

// ErrLost is returned by Attach when the process of the session went away
// without a word.
var ErrLost = errors.New("the process of the session has ended")

// Attach shows session s on t until the session lets go of it, and returns what
// it said then. The session goes on either way.
func Attach(ctx context.Context, s Session, t Screen) (why string, err error) {
	cols, rows := t.Size()
	conn, err := ask(ctx, s, hello{Ask: askAttach, Name: t.Name, PID: os.Getpid(), size: size{cols, rows}})
	if err != nil {
		return "", err
	}
	ctx, leave := context.WithCancel(ctx)
	unhook := context.AfterFunc(ctx, func() { _ = conn.Close() })
	var using sync.WaitGroup // of the terminal, which nothing here reads afterwards
	defer func() {
		leave()
		unhook()
		_ = conn.Close()
		using.Wait()
	}()
	var sending sync.Mutex
	send := func(kind frameKind, body []byte) error {
		sending.Lock()
		defer sending.Unlock()
		return writeFrame(conn, kind, body)
	}
	using.Go(func() {
		defer crash.Recover()
		defer leave() // the end of the input, as when the terminal is gone, ends the visit
		buf := make([]byte, 32<<10)
		for {
			n, err := t.Read(ctx, buf)
			if err != nil || send(frameInput, buf[:n]) != nil {
				return
			}
		}
	})
	using.Go(func() {
		defer crash.Recover()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.Resized:
				cols, rows := t.Size()
				_ = send(frameResize, []byte(encode(size{cols, rows}))) // a lost connection shows in the loop below
			}
		}
	})
	for {
		kind, body, err := readFrame(conn)
		switch {
		case ctx.Err() != nil:
			return "", nil
		case err != nil:
			return "", ErrLost
		case kind == frameLeave:
			return string(body), nil
		case kind == frameOutput:
			if _, err := t.Out.Write(body); err != nil {
				return "", err
			}
		}
	}
}
