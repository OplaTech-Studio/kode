// Package jsonrpc shares the transport core of kode's JSON-RPC style clients
// (DAP, LSP and MCP): a bounded write queue drained by one writer goroutine,
// and the table of calls waiting for an answer. Each protocol keeps its own
// framing, encoding and dispatch.
package jsonrpc

import (
	"context"
	"io"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// WriteQueueFrames bounds frames waiting for the writer goroutine, so a peer
// that stops reading its input blocks that goroutine and never a caller.
const WriteQueueFrames = 64

// Encode turns one message into the bytes of its frame or line.
type Encode func(msg any) ([]byte, error)

// Conn is the send side and pending-call table of one client. R is the
// protocol's reply type; errReply wraps an error into it when a waiting call
// is failed.
type Conn[R any] struct {
	transport io.ReadWriteCloser
	encode    Encode
	closedErr error
	errReply  func(error) R

	writeCh    chan []byte
	writerDone chan struct{}
	done       chan struct{}

	pendingMu sync.Mutex
	pending   map[int64]chan R
	closed    bool
	closeErr  error
}

// NewConn builds the core over transport. closedErr is returned to callers
// when the stream is gone without an error of its own.
func NewConn[R any](transport io.ReadWriteCloser, encode Encode, closedErr error, errReply func(error) R) *Conn[R] {
	return &Conn[R]{
		transport:  transport,
		encode:     encode,
		closedErr:  closedErr,
		errReply:   errReply,
		writeCh:    make(chan []byte, WriteQueueFrames),
		writerDone: make(chan struct{}),
		done:       make(chan struct{}),
		pending:    make(map[int64]chan R),
	}
}

// Send queues msg for the writer goroutine, giving up when ctx ends or the
// stream is gone.
func (c *Conn[R]) Send(ctx context.Context, msg any) error {
	frame, err := c.encode(msg)
	if err != nil {
		return err
	}
	return c.SendFrame(ctx, frame)
}

// SendFrame queues an already encoded frame, giving up when ctx ends or the
// stream is gone, with the reason why it is.
func (c *Conn[R]) SendFrame(ctx context.Context, frame []byte) error {
	if c.ended() {
		return c.CloseErr()
	}
	select {
	case c.writeCh <- frame:
		// A peer may have taken the frame, answered and gone by now: whoever waits for
		// the answer has it, or is told by FailAll that none comes.
		return nil
	case <-c.writerDone:
		return c.CloseErr()
	case <-c.done:
		return c.CloseErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ended reports whether either side of the stream has already stopped, so a
// frame would no longer be drained by the writer goroutine.
func (c *Conn[R]) ended() bool {
	select {
	case <-c.writerDone:
		return true
	case <-c.done:
		return true
	default:
		return false
	}
}

// TrySend queues msg only if the queue has room; it never blocks.
func (c *Conn[R]) TrySend(msg any) {
	frame, err := c.encode(msg)
	if err != nil {
		return
	}
	c.QueueFrame(frame)
}

// QueueFrame queues an already encoded frame only if the queue has room.
func (c *Conn[R]) QueueFrame(frame []byte) bool {
	select {
	case c.writeCh <- frame:
		return true
	default:
		return false
	}
}

// Enqueue blocks until frame is queued or the stream is gone.
func (c *Conn[R]) Enqueue(frame []byte) {
	select {
	case c.writeCh <- frame:
	case <-c.writerDone:
	case <-c.done:
	}
}

// WriteLoop writes queued frames to the transport until the stream ends. A
// peer that takes no more requests is gone: closing the transport ends the
// read side, which fails every waiting call and marks the client dead.
func (c *Conn[R]) WriteLoop() {
	defer crash.Recover()
	defer close(c.writerDone)
	for {
		select {
		case frame := <-c.writeCh:
			if _, err := c.transport.Write(frame); err != nil {
				_ = c.transport.Close()
				return
			}
		case <-c.done:
			return
		}
	}
}

// FinishRead closes Done, telling the writer goroutine and every waiter that
// the read side has ended.
func (c *Conn[R]) FinishRead() {
	close(c.done)
}

// Done is closed when the read side ends.
func (c *Conn[R]) Done() <-chan struct{} { return c.done }

// WriterDone is closed when the writer goroutine exits.
func (c *Conn[R]) WriterDone() <-chan struct{} { return c.writerDone }

// Await registers a call for id, or returns the reason the connection is
// already closed.
func (c *Conn[R]) Await(id int64) (chan R, error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.closed {
		err := c.closeErr
		if err == nil {
			err = c.closedErr
		}
		return nil, err
	}
	ch := make(chan R, 1)
	c.pending[id] = ch
	return ch, nil
}

// Forget removes the call for id without answering it.
func (c *Conn[R]) Forget(id int64) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

// Take removes and returns the answer channel of the call for id.
func (c *Conn[R]) Take(id int64) (chan R, bool) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	return ch, ok
}

// FailAll ends every waiting call with err and marks the connection closed,
// keeping the first error the stream ended with.
func (c *Conn[R]) FailAll(err error) {
	c.pendingMu.Lock()
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	pending := c.pending
	c.pending = make(map[int64]chan R)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		ch <- c.errReply(err)
	}
}

// CloseErr is the error the stream ended with, or closedErr when it ended
// without one.
func (c *Conn[R]) CloseErr() error {
	c.pendingMu.Lock()
	err := c.closeErr
	c.pendingMu.Unlock()
	if err == nil {
		return c.closedErr
	}
	return err
}

// Closed reports whether the connection has failed its pending calls.
func (c *Conn[R]) Closed() bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.closed
}
