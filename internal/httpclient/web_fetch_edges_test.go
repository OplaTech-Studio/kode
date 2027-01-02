package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestWebClientFetchStopsAtEarlyChecks(t *testing.T) {
	t.Parallel()

	publicOnly := httpclient.NewWebClient(httpclient.WebOptions{
		LookupAddr: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dialer should not run")
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := publicOnly.Fetch(ctx, httpclient.WebRequest{URL: "https://public.test/"}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Fetch error = %v, want context.Canceled", err)
	}
	hopErr := errors.New("person said no")
	_, err := publicOnly.Fetch(context.Background(), httpclient.WebRequest{
		URL:   "https://public.test/",
		OnHop: func(context.Context, *url.URL, bool) error { return hopErr },
	})
	if !errors.Is(err, hopErr) {
		t.Errorf("OnHop refusal error = %v, want %v", err, hopErr)
	}
	if _, err := publicOnly.Fetch(context.Background(), httpclient.WebRequest{
		URL:    "https://public.test/",
		Method: "BAD METHOD",
	}); err == nil || !strings.Contains(err.Error(), "build request") {
		t.Errorf("invalid method error = %v, want build request failure", err)
	}
}

func TestWebClientFetchSendsBodyAndDropsCookieHeader(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("Cookie header reached server: %q", r.Header.Get("Cookie"))
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "payload" {
			t.Errorf("body = %q, want payload", body)
		}
		_, _ = io.WriteString(w, "done")
	}))
	t.Cleanup(srv.Close)

	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true})
	resp, err := client.Fetch(context.Background(), httpclient.WebRequest{
		URL:     srv.URL + "/",
		Method:  http.MethodPost,
		Body:    []byte("payload"),
		Headers: map[string]string{"Cookie": "session=secret", "X-Test": "yes"},
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(resp.Body) != "done" {
		t.Fatalf("response body = %q", resp.Body)
	}
}

func TestWebClientFetchRefusesOversizedEventStream(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Repeat("x", 256)+"\n\n")
	}))
	t.Cleanup(srv.Close)

	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, MaxBodyBytes: 64})
	_, err := client.Fetch(context.Background(), httpclient.WebRequest{
		URL: srv.URL + "/",
		OnEventStream: func(_ http.Header, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		},
	})
	if !errors.Is(err, httpclient.ErrBodyTooLarge) {
		t.Fatalf("event stream error = %v, want ErrBodyTooLarge", err)
	}
}

// An address is pasted as the browser shows it, and a model writes it the same way: with letters
// and spaces that no request line may hold. Servers answered 400 or hung up.
func TestWebClientFetchEncodesAnAddressAsABrowserDoes(t *testing.T) {
	t.Parallel()
	var got atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			w.Header()["Location"] = []string{"https://ti\u1ebfngvi\u1ec7t.vn/b\u00e0i?q=h\u1ecdc m\u00e1y"}
			w.WriteHeader(http.StatusFound)
			return
		}
		got.Store(r.Host + " " + r.RequestURI)
	}))
	t.Cleanup(srv.Close)
	client := httpclient.NewWebClient(httpclient.WebOptions{
		TLSConfig: tlsConfigForServer(srv),
		LookupAddr: func(_ context.Context, host string) ([]netip.Addr, error) {
			if strings.ContainsFunc(host, func(r rune) bool { return r >= 0x80 }) {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true} // as the resolver of Go
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})
	const want = "xn--tingvit-5t4cyc.vn /b%C3%A0i?q=h%E1%BB%8Dc%20m%C3%A1y"
	for _, address := range []string{
		"https://ti\u1ebfngvi\u1ec7t.vn/b\u00e0i?q=h\u1ecdc m\u00e1y",
		"https://Tie\u0302\u0301ngVi\u1ec7t.vn/b\u00e0i?q=h\u1ecdc m\u00e1y", // as macOS has it
		"https://public.example/old",
	} {
		_, err := client.Fetch(t.Context(), httpclient.WebRequest{URL: address})
		if err != nil || got.Load() != want {
			t.Errorf("%s: the server was asked for %v (%v), want %s", address, got.Load(), err, want)
		}
	}
	// What is encoded already stays as it is.
	if u, err := httpclient.ParseWebURL("https://public.example/?a=%20&b=c+d#x y"); err != nil || u.RawQuery != "a=%20&b=c+d" {
		t.Errorf("parsed as %v, %v", u, err)
	}
	// Wide delimiters would become real ones, and the rest of the address another host.
	for _, wide := range []string{"\uff0f", "\uff1f", "\uff03", "\uff20", "\uff3c", "\u2100"} {
		if u, err := httpclient.ParseWebURL("https://evil.example" + wide + ".public.example/"); err == nil {
			t.Errorf("%q in a host is parsed as %s", wide, u)
		}
	}
	// These are read as 127.0.0.1, which is refused as that.
	if _, err := client.Fetch(t.Context(), httpclient.WebRequest{URL: "https://\uff11\uff12\uff17.0.0.1/"}); !errors.Is(err, httpclient.ErrDisallowedAddress) {
		t.Errorf("wide digits of this machine: %v, want ErrDisallowedAddress", err)
	}
}
