package jsonrpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/jsonrpc"
)

var (
	errClosed = errors.New("stream closed")
	errEncode = errors.New("cannot encode")
	errWrite  = errors.New("write failed")
	errStream = errors.New("peer hung up")
)

type fakeTransport struct {
	mu      sync.Mutex
	writes  [][]byte
	writeCh chan []byte
	closed  atomic.Int32
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{writeCh: make(chan []byte, 256)}
}

func (f *fakeTransport) Read([]byte) (int, error) { return 0, io.EOF }

func (f *fakeTransport) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.writes = append(f.writes, append([]byte(nil), p...))
	f.mu.Unlock()
	f.writeCh <- append([]byte(nil), p...)
	return len(p), nil
}

func (f *fakeTransport) Close() error {
	f.closed.Add(1)
	return nil
}

type failingTransport struct {
	fakeTransport
}

func (f *failingTransport) Write([]byte) (int, error) { return 0, errWrite }

func encodeMsg(msg any) ([]byte, error) {
	if msg == "bad" {
		return nil, errEncode
	}
	return []byte(fmt.Sprintf("<%v>", msg)), nil
}

func replyFor(err error) string { return "reply:" + err.Error() }

func newConn(transport io.ReadWriteCloser) *jsonrpc.Conn[string] {
	return jsonrpc.NewConn[string](transport, encodeMsg, errClosed, replyFor)
}

func receiveWrite(t *testing.T, conn *jsonrpc.Conn[string], tr *fakeTransport) string {
	t.Helper()
	select {
	case frame := <-tr.writeCh:
		return string(frame)
	case <-conn.WriterDone():
		t.Fatal("writer exited before writing the frame")
		return ""
	case <-conn.Done():
		t.Fatal("read side ended before the frame was written")
		return ""
	}
}

func fillQueue(t *testing.T, conn *jsonrpc.Conn[string]) {
	t.Helper()
	for i := range jsonrpc.WriteQueueFrames {
		if !conn.QueueFrame([]byte(fmt.Sprintf("f%d", i))) {
			t.Fatalf("queue refused frame %d before it was full", i)
		}
	}
}

func TestSendEncodesAndWriteLoopWritesFramesInOrder(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	go conn.WriteLoop()

	ctx := context.Background()
	if err := conn.Send(ctx, "one"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := conn.SendFrame(ctx, []byte("two")); err != nil {
		t.Fatalf("SendFrame: %v", err)
	}
	conn.QueueFrame([]byte("three"))
	conn.TrySend("four")

	for _, want := range []string{"<one>", "two", "three", "<four>"} {
		if got := receiveWrite(t, conn, tr); got != want {
			t.Errorf("wrote %q, want %q", got, want)
		}
	}
	conn.FinishRead()
	select {
	case <-conn.Done():
	case <-t.Context().Done():
		t.Fatal("Done was not closed by FinishRead")
	}
	<-conn.WriterDone()
}

func TestSendReturnsEncodeErrorsWithoutQueueing(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	if err := conn.Send(context.Background(), "bad"); !errors.Is(err, errEncode) {
		t.Fatalf("Send error = %v, want %v", err, errEncode)
	}
	if conn.QueueFrame([]byte("after")) != true {
		t.Fatal("queue should have room after an encode error")
	}
	conn.TrySend("bad")
	go conn.WriteLoop()
	if got := receiveWrite(t, conn, tr); got != "after" {
		t.Fatalf("wrote %q, want frame after the encode error", got)
	}
	conn.FinishRead()
	<-conn.WriterDone()
}

func TestWriteLoopClosesTheTransportOnWriteError(t *testing.T) {
	tr := &failingTransport{fakeTransport: *newFakeTransport()}
	conn := newConn(tr)
	go conn.WriteLoop()
	if err := conn.SendFrame(context.Background(), []byte("lost")); err != nil {
		t.Fatalf("SendFrame: %v", err)
	}
	<-conn.WriterDone()
	if got := tr.closed.Load(); got != 1 {
		t.Errorf("transport Close called %d times, want 1", got)
	}
}

func TestSendFrameWaitsForTheWriterOrContext(t *testing.T) {
	t.Run("context ends while the queue is full", func(t *testing.T) {
		tr := newFakeTransport()
		conn := newConn(tr)
		fillQueue(t, conn)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := conn.SendFrame(ctx, []byte("blocked")); !errors.Is(err, context.Canceled) {
			t.Fatalf("SendFrame error = %v, want context.Canceled", err)
		}
	})
	t.Run("writer drains a slot", func(t *testing.T) {
		tr := newFakeTransport()
		conn := newConn(tr)
		fillQueue(t, conn)
		go conn.WriteLoop()
		done := make(chan error, 1)
		go func() { done <- conn.SendFrame(context.Background(), []byte("next")) }()
		if got := receiveWrite(t, conn, tr); got != "f0" {
			t.Fatalf("first write = %q, want f0", got)
		}
		if err := <-done; err != nil {
			t.Fatalf("SendFrame: %v", err)
		}
		conn.FinishRead()
		<-conn.WriterDone()
	})
	t.Run("read side ended", func(t *testing.T) {
		tr := newFakeTransport()
		conn := newConn(tr)
		fillQueue(t, conn)
		conn.FinishRead()
		if err := conn.SendFrame(context.Background(), []byte("late")); !errors.Is(err, errClosed) {
			t.Fatalf("SendFrame error = %v, want %v", err, errClosed)
		}
	})
	t.Run("writer ended", func(t *testing.T) {
		tr := &failingTransport{fakeTransport: *newFakeTransport()}
		conn := newConn(tr)
		fillQueue(t, conn)
		go conn.WriteLoop()
		<-conn.WriterDone()
		if err := conn.SendFrame(context.Background(), []byte("late")); !errors.Is(err, errClosed) {
			t.Fatalf("SendFrame error = %v, want %v", err, errClosed)
		}
	})
}

func TestSendAfterTheReadSideEndsIsRefused(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	conn.FinishRead()
	for i := range 20 {
		if err := conn.SendFrame(context.Background(), []byte("late")); !errors.Is(err, errClosed) {
			t.Fatalf("attempt %d: SendFrame error = %v, want %v", i, err, errClosed)
		}
	}
}

func TestSendSaysWhyTheStreamEnded(t *testing.T) {
	conn := newConn(newFakeTransport())
	why := errors.New("frame of 64 MiB")
	conn.FailAll(why)
	conn.FinishRead()
	if err := conn.SendFrame(context.Background(), []byte("late")); !errors.Is(err, why) {
		t.Errorf("SendFrame error = %v, want %v", err, why)
	}
}

func TestQueueFrameAndTrySendDoNotBlockWhenFull(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	fillQueue(t, conn)
	if conn.QueueFrame([]byte("extra")) {
		t.Fatal("QueueFrame accepted a frame on a full queue")
	}
	conn.TrySend("dropped")
	conn.TrySend("bad")
	go conn.WriteLoop()
	if got := receiveWrite(t, conn, tr); got != "f0" {
		t.Fatalf("first write = %q, want f0", got)
	}
	conn.FinishRead()
	<-conn.WriterDone()
}

func TestEnqueueUnblocksWhenTheReadSideEnds(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	fillQueue(t, conn)
	done := make(chan struct{})
	go func() {
		conn.Enqueue([]byte("waiting"))
		close(done)
	}()
	conn.FinishRead()
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("Enqueue stayed blocked after the read side ended")
	}
}

func TestAwaitFindAndFailPendingCalls(t *testing.T) {
	tr := newFakeTransport()
	conn := newConn(tr)
	ch1, err := conn.Await(1)
	if err != nil {
		t.Fatalf("Await(1): %v", err)
	}
	ch2, err := conn.Await(2)
	if err != nil {
		t.Fatalf("Await(2): %v", err)
	}
	ch3, err := conn.Await(3)
	if err != nil {
		t.Fatalf("Await(3): %v", err)
	}
	conn.Forget(1)
	if _, ok := conn.Take(2); !ok {
		t.Fatal("Take(2) missed a registered call")
	}
	if _, ok := conn.Take(2); ok {
		t.Fatal("Take(2) returned a forgotten call twice")
	}
	conn.FailAll(errStream)

	select {
	case got := <-ch3:
		if got != "reply:"+errStream.Error() {
			t.Errorf("failed call got %q", got)
		}
	default:
		t.Fatal("FailAll did not answer the waiting call")
	}
	for id, ch := range map[int64]chan string{1: ch1, 2: ch2} {
		select {
		case got := <-ch:
			t.Errorf("call %d was answered after being removed: %q", id, got)
		default:
		}
	}
	if !conn.Closed() {
		t.Fatal("connection is not marked closed")
	}
	if !errors.Is(conn.CloseErr(), errStream) {
		t.Fatalf("CloseErr = %v, want %v", conn.CloseErr(), errStream)
	}
	if _, err := conn.Await(4); !errors.Is(err, errStream) {
		t.Fatalf("Await after close = %v, want %v", err, errStream)
	}
}

func TestCloseErrKeepsTheFirstErrorOrTheDefault(t *testing.T) {
	conn := newConn(newFakeTransport())
	if !errors.Is(conn.CloseErr(), errClosed) {
		t.Fatalf("CloseErr before failure = %v, want %v", conn.CloseErr(), errClosed)
	}
	conn.FailAll(nil)
	if !errors.Is(conn.CloseErr(), errClosed) {
		t.Fatalf("CloseErr after a nil error = %v, want %v", conn.CloseErr(), errClosed)
	}
	if !conn.Closed() {
		t.Fatal("FailAll(nil) did not mark the connection closed")
	}

	conn = newConn(newFakeTransport())
	conn.FailAll(errStream)
	conn.FailAll(errWrite)
	if !errors.Is(conn.CloseErr(), errStream) {
		t.Fatalf("CloseErr = %v, want the first error %v", conn.CloseErr(), errStream)
	}
	if _, err := conn.Await(1); !errors.Is(err, errStream) {
		t.Fatalf("Await after close = %v, want %v", err, errStream)
	}
}
