package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

type cdpRequest struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId,omitempty"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
}

type cdpErrorObject struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *cdpErrorObject) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("cdp error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpWireMessage struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpErrorObject `json:"error,omitempty"`
}

type cdpEvent struct {
	SessionID string
	Method    string
	Params    json.RawMessage
}

type cdpCallReply struct {
	result json.RawMessage
	err    error
}

// cdpClient multiplexes Chrome DevTools Protocol JSON commands and asynchronous
// events over a single loopback WSConn without blocking the reader loop.
type cdpClient struct {
	ws     *WSConn
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	nextID atomic.Int64

	mu      sync.Mutex
	closed  bool
	closeEr error
	pending map[int64]chan cdpCallReply

	onEvent func(connCtx context.Context, ev cdpEvent)
}

func newCDPClient(baseCtx context.Context, ws *WSConn, onEvent func(connCtx context.Context, ev cdpEvent)) *cdpClient {
	connCtx, cancel := context.WithCancel(context.WithoutCancel(baseCtx))
	c := &cdpClient{
		ws:      ws,
		ctx:     connCtx,
		cancel:  cancel,
		done:    make(chan struct{}),
		pending: make(map[int64]chan cdpCallReply),
		onEvent: onEvent,
	}
	go c.readLoop()
	return c
}

func (c *cdpClient) readLoop() {
	defer close(c.done)
	defer crash.Recover()
	for {
		op, payload, err := c.ws.ReadMessage(c.ctx)
		if err != nil {
			c.failAll(err)
			return
		}
		if op != OpcodeText {
			continue
		}
		var msg cdpWireMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				var callErr error
				if msg.Error != nil {
					callErr = msg.Error
				}
				ch <- cdpCallReply{result: msg.Result, err: callErr}
			}
			continue
		}
		if msg.Method != "" && c.onEvent != nil {
			c.onEvent(c.ctx, cdpEvent{
				SessionID: msg.SessionID,
				Method:    msg.Method,
				Params:    msg.Params,
			})
		}
	}
}

func (c *cdpClient) failAll(err error) {
	if err == nil {
		err = errors.New("cdp connection closed")
	}
	c.mu.Lock()
	c.closed = true
	if c.closeEr == nil {
		c.closeEr = err
	}
	waiters := c.pending
	c.pending = make(map[int64]chan cdpCallReply)
	c.mu.Unlock()

	for _, ch := range waiters {
		ch <- cdpCallReply{err: err}
	}
}

// Call sends a CDP request (optionally scoped to sessionID) and decodes the JSON result into out.
func (c *cdpClient) Call(ctx context.Context, sessionID, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	replyCh := make(chan cdpCallReply, 1)

	c.mu.Lock()
	if c.closed {
		err := c.closeEr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("cdp connection closed")
		}
		return err
	}
	c.pending[id] = replyCh
	c.mu.Unlock()

	rawReq, err := json.Marshal(cdpRequest{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	})
	if err != nil {
		c.removePending(id)
		return fmt.Errorf("marshal %s: %w", method, err)
	}

	if err := c.ws.WriteText(ctx, rawReq); err != nil {
		c.removePending(id)
		return fmt.Errorf("send %s: %w", method, err)
	}

	select {
	case rep := <-replyCh:
		if rep.err != nil {
			return fmt.Errorf("%s: %w", method, rep.err)
		}
		if out != nil && len(rep.result) > 0 {
			if err := json.Unmarshal(rep.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	case <-c.done:
		c.removePending(id)
		return errors.New("cdp connection closed while awaiting " + method)
	}
}

func (c *cdpClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *cdpClient) Close() error {
	if c == nil {
		return nil
	}
	c.cancel()
	err := c.ws.Close()
	<-c.done
	return err
}
