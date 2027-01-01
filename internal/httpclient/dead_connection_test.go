package httpclient

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// wire passes connections on to a server. Those that are there when it is cut stay open and bring nothing
// more, as after a night in which a router has forgotten them; new ones work.
type wire struct {
	net.Listener
	mu   sync.Mutex
	dead chan struct{}
	all  []net.Conn
}

func newWire(t *testing.T, to string) *wire {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &wire{Listener: l, dead: make(chan struct{})}
	t.Cleanup(func() {
		_ = l.Close()
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, c := range w.all {
			_ = c.Close()
		}
	})
	go func() {
		for {
			from, err := l.Accept()
			if err != nil {
				return
			}
			server, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", to)
			if err != nil {
				_ = from.Close()
				continue
			}
			w.mu.Lock()
			dead := w.dead
			w.all = append(w.all, from, server)
			w.mu.Unlock()
			go pass(server, from, dead)
			go pass(from, server, dead)
		}
	}()
	return w
}

func pass(to, from net.Conn, dead chan struct{}) {
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		select {
		case <-dead:
			_, _ = io.Copy(io.Discard, from) // it takes what comes and says nothing
			return
		default:
		}
		if _, lost := to.Write(buf[:n]); err != nil || lost != nil {
			_, _ = to.Close(), from.Close()
			return
		}
	}
}

func (w *wire) cut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.dead)
	w.dead = make(chan struct{})
}

// After the computer has slept an answer that was coming breaks off, and the request that is made again gets
// a connection of its own. Over HTTP/2 it went into the dead one, and so did every other until the turn ended
// with an error.
func TestARequestDoesNotGoIntoADeadConnection(t *testing.T) {
	t.Parallel()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			_, _ = io.WriteString(w, "the first word")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	between := newWire(t, srv.Listener.Addr().String())
	tr := DefaultTransport(time.Minute)
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.SendPingTimeout+tr.HTTP2.PingTimeout > time.Minute {
		t.Fatalf("a dead connection is not noticed within a minute: %+v", tr.HTTP2)
	}
	tr.HTTP2.SendPingTimeout, tr.HTTP2.PingTimeout = 200*time.Millisecond, 200*time.Millisecond // not to wait for so long
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	c := New(WithTransport(tr))
	get := func(path string) (string, error) {
		ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+between.Addr().String()+path, nil)
		if err != nil {
			return "", err
		}
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		first := make([]byte, len("the first word"))
		n, _ := io.ReadFull(resp.Body, first)
		if path == "/stream" {
			between.cut()
		}
		rest, err := io.ReadAll(resp.Body)
		return string(first[:n]) + string(rest), err
	}
	if proto, err := get("/"); err != nil || proto != "HTTP/2.0" {
		t.Fatalf("it speaks %q, %v", proto, err)
	}
	if got, err := get("/stream"); got != "the first word" || !IsRetryableError(err) {
		t.Errorf("the answer that was coming ends with %q, %v, which is not asked for again", got, err)
	}
	if proto, err := get("/"); err != nil || proto != "HTTP/2.0" {
		t.Errorf("the next request: %q, %v", proto, err)
	}
}
