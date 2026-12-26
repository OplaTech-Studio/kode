package ui

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// ctxReader moves the blocking read of the input onto one background goroutine,
// so a ReadLine waiting for a key can return as soon as its context is canceled
// (SIGTERM at the prompt) instead of when the next byte arrives. Bytes read after
// a cancel are kept for the next ReadLine.
type ctxReader struct {
	src     io.Reader
	once    sync.Once
	reqs    chan struct{} // one request per source Read: no reading ahead
	chunks  chan []byte
	err     error // set before chunks is closed
	pending []byte
	asked   bool // a request is out and its chunk has not been received
	closed  bool // the source returned an error; err holds it
	ctx     context.Context
	poked   chan struct{} // see poke
	pokable bool          // Read waits for a new key, and not for the rest of one or of a paste
	last    atomic.Int64  // when a key came in, in Unix nanoseconds
}

// errPoked ends a Read that waits for input without any.
var errPoked = errors.New("input poked")

// poke ends the wait for a new key, or the next such wait. Its reader then has an
// event that means nothing, after which every open dialog and list draws itself
// again.
func (r *ctxReader) poke() {
	r.once.Do(r.start)
	select {
	case r.poked <- struct{}{}:
	default:
	}
}

// NewInput returns src for several editors that use it one after the other. The
// read of one that is done may still wait for a key, which then belongs to the
// next one.
func NewInput(src io.Reader) io.Reader { return &ctxReader{src: src} }

// Fd is that of the source, or no descriptor.
func (r *ctxReader) Fd() uintptr {
	if f, ok := r.src.(interface{ Fd() uintptr }); ok {
		return f.Fd()
	}
	return ^uintptr(0)
}

func (r *ctxReader) Read(p []byte) (int, error) {
	r.once.Do(r.start)
	if len(r.pending) == 0 {
		if r.closed {
			return 0, r.err
		}
		var done <-chan struct{}
		if r.ctx != nil {
			done = r.ctx.Done()
		}
		var poked <-chan struct{}
		if r.pokable {
			poked = r.poked
		}
		if !r.asked {
			r.reqs <- struct{}{}
			r.asked = true
		}
		select {
		case <-done:
			return 0, r.ctx.Err()
		case <-poked:
			return 0, errPoked
		case chunk, ok := <-r.chunks:
			r.asked = false
			if !ok {
				r.closed = true
				return 0, r.err
			}
			r.pending = chunk
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// waitMore reports whether input is ready to read within d: bytes already
// read, or a chunk that arrives in time. A canceled context or a closed
// source report false. Callers hold the Editor's inputMu.
func (r *ctxReader) waitMore(d time.Duration) bool {
	r.once.Do(r.start)
	if len(r.pending) > 0 {
		return true
	}
	if r.closed {
		return false
	}
	var done <-chan struct{}
	if r.ctx != nil {
		done = r.ctx.Done()
	}
	if !r.asked {
		r.reqs <- struct{}{}
		r.asked = true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case chunk, ok := <-r.chunks:
		r.asked = false
		if !ok {
			r.closed = true
			return false
		}
		r.pending = chunk
		return true
	case <-timer.C:
	case <-done:
	}
	return false
}

// discard drops the bytes read from the source that nobody consumed yet: the
// rest of the current chunk and a chunk already delivered. Callers hold the
// Editor's inputMu, which also guards every Read. The source is read only on
// request: by a prompt waiting for a key, or in fullscreen by the pump, which
// turns keys typed during a turn into the input box's text right away. Keys
// nobody has asked for yet wait in the terminal's own queue, which
// FlushInput empties.
// ponytail: a Read canceled by its context (the pump stopping for a prompt,
// SIGTERM, Ctrl+C at a prompt) leaves its request out; keys that request
// picks up later can arrive just after discard.
func (r *ctxReader) discard() []byte {
	dropped := r.pending
	r.pending = nil
	select {
	case chunk, ok := <-r.chunks:
		r.asked = false
		if !ok {
			r.closed = true
		} else {
			dropped = append(dropped, chunk...)
		}
	default:
	}
	return dropped
}

func (r *ctxReader) start() {
	r.reqs = make(chan struct{}, 1)
	r.poked = make(chan struct{}, 1)
	r.chunks = make(chan []byte)
	go func() {
		defer crash.Recover()
		defer close(r.chunks)
		for range r.reqs {
			// Read until the source yields bytes or fails; a zero-byte read
			// without an error must not leave the request unanswered.
			for {
				buf := make([]byte, 4096)
				n, err := r.src.Read(buf)
				if n > 0 {
					r.last.Store(time.Now().UnixNano())
					r.chunks <- buf[:n]
				}
				if err != nil {
					r.err = err
					return
				}
				if n > 0 {
					break
				}
			}
		}
	}()
}
