// Package browser drives a local headless Chrome or Chromium instance over the
// Chrome DevTools Protocol (CDP) on an inherited pipe pair
// (--remote-debugging-pipe), so no TCP endpoint exists that another local
// process could use to drive it, with isolated temporary profiles,
// pre-request URL/SSRF/domain guards, and untrusted output tagging.
package browser

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	// maxCDPMessageBytes bounds a single CDP message in either direction
	// (16 MiB fits a base64 PNG screenshot while blocking memory bombs).
	maxCDPMessageBytes = 16 << 20
	pipeReaderBufSize  = 32 << 10
)

// errCDPMessageTooLarge is returned before a message grows past the cap.
var errCDPMessageTooLarge = errors.New("cdp message exceeds size limit")

// cdpPipe carries NUL-terminated CDP JSON messages: kode writes to Chrome's
// fd 3 and reads Chrome's fd 4. A failed or timed-out write may leave half a
// message in the pipe, so it closes the pipe pair rather than let the next
// message be parsed together with the fragment.
type cdpPipe struct {
	w        *os.File
	r        *os.File
	br       *bufio.Reader
	maxBytes int

	writeMu   sync.Mutex
	closeOnce sync.Once
}

func newCDPPipe(w, r *os.File, maxBytes int) *cdpPipe {
	return &cdpPipe{w: w, r: r, br: bufio.NewReaderSize(r, pipeReaderBufSize), maxBytes: maxBytes}
}

// ReadMessage returns the next message without its NUL terminator. Only the
// CDP reader goroutine calls it; Close unblocks it.
func (p *cdpPipe) ReadMessage() ([]byte, error) {
	var msg []byte
	for {
		chunk, err := p.br.ReadSlice(0)
		if len(msg)+len(chunk) > p.maxBytes+1 {
			_ = p.Close()
			return nil, fmt.Errorf("%w: more than %d bytes", errCDPMessageTooLarge, p.maxBytes)
		}
		msg = append(msg, chunk...)
		switch {
		case err == nil:
			return msg[:len(msg)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
		default:
			return nil, err
		}
	}
}

// WriteMessage sends payload plus its NUL terminator, bounded by ctx.
func (p *cdpPipe) WriteMessage(ctx context.Context, payload []byte) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if len(payload) > p.maxBytes {
		return fmt.Errorf("%w: outgoing %d bytes", errCDPMessageTooLarge, len(payload))
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	dl, _ := ctx.Deadline()
	_ = p.w.SetWriteDeadline(dl)
	expired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(expired)
		_ = p.w.SetWriteDeadline(time.Now())
	})
	defer func() {
		// A cancel that came too late for this write must not expire the next.
		if !stop() {
			<-expired
		}
	}()

	if _, err := p.w.Write(append(payload, 0)); err != nil {
		_ = p.Close()
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			// The file deadline is ctx's deadline and can fire just before ctx does.
			return context.DeadlineExceeded
		}
		return err
	}
	return nil
}

// Close closes both ends kode holds. Chrome reads EOF on fd 3 and exits.
func (p *cdpPipe) Close() error {
	if p == nil {
		return nil
	}
	var err error
	p.closeOnce.Do(func() {
		err = errors.Join(p.w.Close(), p.r.Close())
	})
	return err
}
