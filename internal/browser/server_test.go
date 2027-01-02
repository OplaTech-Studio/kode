package browser

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// A page that asks a server which is not running is to see that, as without kode: the proxy
// answered 403 for it, and the model looked for what had forbidden the request.
func TestTheProxyAnswersForNoServer(t *testing.T) {
	t.Parallel()
	gone := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(gone)
	}))
	t.Cleanup(slow.Close)
	why := make(chan error, 1)
	p, err := startEgressProxy(t.Context(), httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true}), func(string) error { return nil }, func(_ string, err error) { why <- err }, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	ask := func(address string) net.Conn {
		t.Helper()
		var d net.Dialer
		conn, err := d.DialContext(t.Context(), "tcp", p.Addr())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.WriteString(conn, "GET http://"+address+"/ HTTP/1.1\r\nHost: "+address+"\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		return conn
	}

	unused, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = unused.Close()
	if said, err := io.ReadAll(ask(unused.Addr().String())); err != nil || len(said) != 0 {
		t.Errorf("for a server that is not there the proxy said %q, %v", said, err)
	}
	if err := <-why; !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("the reason is %v, want the refused connection", err)
	}

	// Who waits for a slow server and gives up frees it, and the place in the proxy.
	waiting := ask(strings.TrimPrefix(slow.URL, "http://"))
	time.Sleep(50 * time.Millisecond)
	_ = waiting.Close()
	select {
	case <-gone:
	case <-time.After(20 * time.Second):
		t.Error("the server still works for a page that has hung up")
	}
}
