package browser

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestPipe returns a cdpPipe and Chrome's side of it: chromeIn is what
// Chrome would read on fd 3, chromeOut what it would write on fd 4.
func newTestPipe(t *testing.T, maxBytes int) (p *cdpPipe, chromeIn, chromeOut *os.File) {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p = newCDPPipe(inW, outR, maxBytes)
	t.Cleanup(func() {
		_ = p.Close()
		_ = inR.Close()
		_ = outW.Close()
	})
	return p, inR, outW
}

func TestCDPPipeFramingAndBounds(t *testing.T) {
	t.Run("splits NUL-terminated messages across and within writes", func(t *testing.T) {
		p, _, chromeOut := newTestPipe(t, 1<<20)
		big := strings.Repeat("x", 3*pipeReaderBufSize)
		go func() {
			_, _ = chromeOut.Write([]byte(`{"id":1}` + "\x00" + `{"id"`))
			_, _ = chromeOut.Write([]byte(`:2}` + "\x00" + big + "\x00"))
		}()
		for _, want := range []string{`{"id":1}`, `{"id":2}`, big} {
			got, err := p.ReadMessage()
			if err != nil || string(got) != want {
				t.Fatalf("ReadMessage = (%.40q, %v), want %.40q", got, err, want)
			}
		}
	})

	t.Run("writes the NUL terminator", func(t *testing.T) {
		p, chromeIn, _ := newTestPipe(t, 1<<20)
		if err := p.WriteMessage(t.Context(), []byte(`{"id":7}`)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 16)
		n, err := chromeIn.Read(buf)
		if err != nil || string(buf[:n]) != `{"id":7}`+"\x00" {
			t.Fatalf("Chrome read %q, %v", buf[:n], err)
		}
	})

	t.Run("of a message beyond the cap only the beginning is kept, and the next one is read", func(t *testing.T) {
		p, _, chromeOut := newTestPipe(t, 4096)
		go func() {
			_, _ = chromeOut.Write([]byte(`{"id":12,"result":"` + strings.Repeat("A", 128<<10) + "\x00" + `{"id":13}` + "\x00"))
		}()
		if got, err := p.ReadMessage(); !errors.Is(err, errCDPMessageTooLarge) || len(got) != keptOfTooLarge || !strings.HasPrefix(string(got), `{"id":12,`) {
			t.Fatalf("ReadMessage = (%.80q, %v), want its first %d bytes and errCDPMessageTooLarge", got, err, keptOfTooLarge)
		}
		if got, err := p.ReadMessage(); err != nil || string(got) != `{"id":13}` {
			t.Fatalf("the next ReadMessage = (%q, %v)", got, err)
		}
	})

	t.Run("refuses an oversized outgoing message", func(t *testing.T) {
		p, _, _ := newTestPipe(t, 16)
		if err := p.WriteMessage(t.Context(), make([]byte, 17)); !errors.Is(err, errCDPMessageTooLarge) {
			t.Fatalf("WriteMessage error = %v, want errCDPMessageTooLarge", err)
		}
	})

	t.Run("a write Chrome never reads times out and closes the pipe", func(t *testing.T) {
		p, _, _ := newTestPipe(t, 32<<20)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		// Larger than any pipe buffer, so the write blocks until the deadline.
		err := p.WriteMessage(ctx, make([]byte, 16<<20))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WriteMessage error = %v, want context.DeadlineExceeded", err)
		}
		if _, err := p.ReadMessage(); err == nil {
			t.Fatal("pipe still readable after a partial write")
		}
	})

	t.Run("Chrome exiting ends the reader", func(t *testing.T) {
		p, _, chromeOut := newTestPipe(t, 1<<20)
		_ = chromeOut.Close()
		if _, err := p.ReadMessage(); err == nil {
			t.Fatal("ReadMessage returned no error after Chrome closed its end")
		}
	})
}

// A handler may start while a tool call already waits for earlier ones (a CDP
// event arriving mid-wait); wait returns only once every handler is done.
func TestFetchCountAllowsAddDuringWait(t *testing.T) {
	var f fetchCount
	f.add()
	returned := make(chan struct{})
	go func() {
		f.wait()
		close(returned)
	}()
	time.Sleep(10 * time.Millisecond)
	f.add() // a new handler starts while wait is blocked
	f.done()
	select {
	case <-returned:
		t.Fatal("wait returned with a handler still in flight")
	case <-time.After(20 * time.Millisecond):
	}
	f.done()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return after every handler finished")
	}
}

// A write whose context ends just after it finished must not break the next
// write: that one closes the pipe, and with it the browser.
func TestLateCancelDoesNotBreakTheNextWrite(t *testing.T) {
	newPipe := func() (*cdpPipe, func()) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		er, ew, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		p := newCDPPipe(pw, er, 1<<20)
		return p, func() { _ = p.Close(); _ = pr.Close(); _ = ew.Close() }
	}
	p, done := newPipe()
	defer func() { done() }()
	first, broken := 0, 0
	var spin atomic.Int64
	for i := range 20000 {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for range i % 60 {
				spin.Add(1)
			}
			cancel()
		}()
		if p.WriteMessage(ctx, []byte("{}")) != nil {
			// The cancelled call itself failed: allowed, start over.
			first++
			done()
			p, done = newPipe()
			continue
		}
		next, cancelNext := context.WithTimeout(context.Background(), 10*time.Second)
		err := p.WriteMessage(next, []byte("{}"))
		cancelNext()
		if err != nil {
			broken++
			t.Logf("round %d: write with 10s left failed: %v", i, err)
			done()
			p, done = newPipe()
			if broken == 3 {
				break
			}
		}
	}
	t.Logf("%d of the writes were cancelled in time", first)
	if broken > 0 {
		t.Fatalf("%d healthy writes failed after an earlier, successful write was cancelled late (%d writes were cancelled in time)", broken, first)
	}
}
