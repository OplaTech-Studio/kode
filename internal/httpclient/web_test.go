package httpclient_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func tlsConfigForServer(srv *httptest.Server) *tls.Config {
	tr := srv.Client().Transport.(*http.Transport)
	cfg := tr.TLSClientConfig.Clone()
	cfg.InsecureSkipVerify = true
	return cfg
}

func TestWebClientBlocksRedirectAndDirectSSRFTargets(t *testing.T) {
	t.Parallel()

	var backendHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		backendHits.Add(1)
		_, _ = io.WriteString(w, "reached forbidden target")
	}))
	t.Cleanup(tlsSrv.Close)

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		backendHits.Add(1)
		_, _ = io.WriteString(w, "reached plain http")
	}))
	t.Cleanup(plainSrv.Close)

	dns := map[string][]netip.Addr{
		"public.example":     {netip.MustParseAddr("93.184.216.34")},
		"loopback.internal":  {netip.MustParseAddr("127.0.0.1")},
		"meta.internal":      {netip.MustParseAddr("169.254.169.254")},
		"rfc1918a.internal":  {netip.MustParseAddr("10.0.0.42")},
		"rfc1918b.internal":  {netip.MustParseAddr("172.16.5.4")},
		"rfc1918c.internal":  {netip.MustParseAddr("192.168.1.10")},
		"cgnat.internal":     {netip.MustParseAddr("100.100.100.200")},
		"mapped.internal":    {netip.MustParseAddr("::ffff:127.0.0.1")},
		"mappedm.internal":   {netip.MustParseAddr("::ffff:169.254.169.254")},
		"linkloc.internal":   {netip.MustParseAddr("fe80::1")},
		"ula.internal":       {netip.MustParseAddr("fd00:ec2::254")},
		"nat64.internal":     {netip.MustParseAddr("64:ff9b::a9fe:a9fe")},
		"sixtofour.internal": {netip.MustParseAddr("2002:7f00:0001::1")},
	}

	var dialedMu sync.Mutex
	var dialed []string

	client := httpclient.NewWebClient(httpclient.WebOptions{
		TLSConfig: tlsConfigForServer(tlsSrv),
		LookupAddr: func(_ context.Context, host string) ([]netip.Addr, error) {
			if addrs, ok := dns[strings.ToLower(host)]; ok {
				return addrs, nil
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				return []netip.Addr{ip}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		},
		DialContext: func(ctx context.Context, network, ipPort string) (net.Conn, error) {
			dialedMu.Lock()
			dialed = append(dialed, ipPort)
			dialedMu.Unlock()
			host, _, err := net.SplitHostPort(ipPort)
			if err != nil {
				return nil, err
			}
			// Only public IP 93.184.216.34 may ever reach the dialer.
			if host != "93.184.216.34" {
				t.Errorf("dialer invoked with non-public IP %q", ipPort)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, tlsSrv.Listener.Addr().String())
		},
	})

	redirectTargets := []struct {
		name   string
		target string
		want   error
	}{
		{"redirect to plain http", "http://public.example/plain", httpclient.ErrDisallowedScheme},
		{"redirect to local plain http server", plainSrv.URL, httpclient.ErrDisallowedScheme},
		{"redirect to 127.0.0.1 literal", "https://127.0.0.1/admin", httpclient.ErrDisallowedAddress},
		{"redirect to localhost", "https://localhost/admin", httpclient.ErrDisallowedAddress},
		{"redirect to 169.254.169.254 literal", "https://169.254.169.254/latest/meta-data/", httpclient.ErrDisallowedAddress},
		{"redirect to metadata hostname", "https://meta.internal/latest/meta-data/", httpclient.ErrDisallowedAddress},
		{"redirect to 10.0.0.0/8", "https://rfc1918a.internal/secret", httpclient.ErrDisallowedAddress},
		{"redirect to 172.16.0.0/12", "https://rfc1918b.internal/secret", httpclient.ErrDisallowedAddress},
		{"redirect to 192.168.0.0/16", "https://rfc1918c.internal/secret", httpclient.ErrDisallowedAddress},
		{"redirect to CGNAT 100.64/10 metadata", "https://cgnat.internal/latest/meta-data/", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6-mapped loopback literal", "https://[::ffff:127.0.0.1]/admin", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6-mapped loopback DNS", "https://mapped.internal/admin", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6-mapped metadata DNS", "https://mappedm.internal/meta", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6 link-local literal", "https://[fe80::1]/admin", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6 link-local DNS", "https://linkloc.internal/admin", httpclient.ErrDisallowedAddress},
		{"redirect to IPv6 ULA metadata", "https://ula.internal/latest", httpclient.ErrDisallowedAddress},
		{"redirect to NAT64 embedded metadata", "https://nat64.internal/latest", httpclient.ErrDisallowedAddress},
		{"redirect to 6to4 embedded loopback", "https://sixtofour.internal/admin", httpclient.ErrDisallowedAddress},
	}

	for _, tc := range redirectTargets {
		t.Run(tc.name, func(t *testing.T) {
			u := "https://public.example/redirect?to=" + url.QueryEscape(tc.target)
			_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: u})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Fetch(%s) err = %v, want %v", tc.target, err, tc.want)
			}
		})
	}

	for _, direct := range []struct {
		name string
		url  string
		want error
	}{
		{"direct plain http non-loopback", "http://public.example/doc", httpclient.ErrDisallowedScheme},
		{"direct plain http loopback without opt-in", "http://127.0.0.1:8080/doc", httpclient.ErrDisallowedAddress},
		{"direct https loopback without opt-in", "https://127.0.0.1/doc", httpclient.ErrDisallowedAddress},
		{"direct metadata IP", "https://169.254.169.254/latest/meta-data/", httpclient.ErrDisallowedAddress},
		{"direct IPv6-mapped metadata", "https://[::ffff:169.254.169.254]/", httpclient.ErrDisallowedAddress},
		{"direct IPv6 zone link-local", "https://[fe80::1%25lo0]/", httpclient.ErrDisallowedAddress},
		{"ftp scheme", "ftp://public.example/file", httpclient.ErrDisallowedScheme},
	} {
		t.Run(direct.name, func(t *testing.T) {
			_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: direct.url})
			if !errors.Is(err, direct.want) {
				t.Fatalf("Fetch(%s) err = %v, want %v", direct.url, err, direct.want)
			}
		})
	}

	if got := backendHits.Load(); got != 0 {
		t.Fatalf("forbidden backend was reached %d times", got)
	}
}

func TestWebClientPinsResolvedIPAgainstDNSRebinding(t *testing.T) {
	t.Parallel()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/step1" {
			// Same-host redirect: an unpinned client re-resolves rebind.example
			// on hop 2 (or between pre-check and dial) and hits 169.254.169.254.
			http.Redirect(w, r, "https://rebind.example/step2", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "public content")
	}))
	t.Cleanup(tlsSrv.Close)

	var lookups atomic.Int32
	var dialed []string
	var mu sync.Mutex

	client := httpclient.NewWebClient(httpclient.WebOptions{
		TLSConfig: tlsConfigForServer(tlsSrv),
		LookupAddr: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "mixed.example" {
				return []netip.Addr{
					netip.MustParseAddr("93.184.216.34"),
					netip.MustParseAddr("169.254.169.254"),
				}, nil
			}
			n := lookups.Add(1)
			if n == 1 {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		},
		DialContext: func(ctx context.Context, network, ipPort string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, ipPort)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, tlsSrv.Listener.Addr().String())
		},
	})

	// Request 1: lookup #1 returns 93.184.216.34; redirect back to rebind.example
	// must reuse the pinned public IP and never dial 169.254.169.254.
	resp, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: "https://rebind.example/step1"})
	if err != nil {
		t.Fatalf("first Fetch failed: %v", err)
	}
	if string(resp.Body) != "public content" {
		t.Fatalf("resp.Body = %q", resp.Body)
	}
	mu.Lock()
	gotDialed := append([]string(nil), dialed...)
	mu.Unlock()
	if len(gotDialed) == 0 {
		t.Fatal("expected DialContext to be called")
	}
	for _, d := range gotDialed {
		if !strings.HasPrefix(d, "93.184.216.34:") {
			t.Fatalf("dialed %q, want pinned public IP 93.184.216.34", d)
		}
	}

	// Request 2: a fresh request resolves rebind.example again; DNS now returns
	// 169.254.169.254 and must be blocked before DialContext is called.
	dialCountBefore := len(gotDialed)
	_, err = client.Fetch(context.Background(), httpclient.WebRequest{URL: "https://rebind.example/step2"})
	if !errors.Is(err, httpclient.ErrDisallowedAddress) {
		t.Fatalf("rebound second request err = %v, want ErrDisallowedAddress", err)
	}
	mu.Lock()
	dialCountAfter := len(dialed)
	mu.Unlock()
	if dialCountAfter != dialCountBefore {
		t.Fatalf("rebound private IP reached DialContext (%d -> %d)", dialCountBefore, dialCountAfter)
	}

	// Request 3: mixed public + metadata A records in one DNS answer must fail closed.
	_, err = client.Fetch(context.Background(), httpclient.WebRequest{URL: "https://mixed.example/"})
	if !errors.Is(err, httpclient.ErrDisallowedAddress) {
		t.Fatalf("mixed RRset err = %v, want ErrDisallowedAddress", err)
	}
}

func TestWebClientEnforcesRedirectLimitBodyCapSlowlorisAndNoCookies(t *testing.T) {
	t.Parallel()

	t.Run("caps redirects at 5 hops and never forwards cookies", func(t *testing.T) {
		t.Parallel()
		var sawCookie atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Cookie") != "" {
				sawCookie.Store(true)
			}
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "secret-cookie"})
			switch r.URL.Path {
			case "/h0":
				http.Redirect(w, r, "/h1", http.StatusFound)
			case "/h1":
				http.Redirect(w, r, "/h2", http.StatusFound)
			case "/h2":
				http.Redirect(w, r, "/h3", http.StatusFound)
			case "/h3":
				http.Redirect(w, r, "/h4", http.StatusFound)
			case "/h4":
				http.Redirect(w, r, "/h5", http.StatusFound)
			case "/h5":
				if r.URL.Query().Get("more") == "1" {
					http.Redirect(w, r, "/h6", http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, "five hops ok")
			default:
				_, _ = io.WriteString(w, "six hops should fail")
			}
		}))
		t.Cleanup(srv.Close)

		client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true})
		resp, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: srv.URL + "/h0"})
		if err != nil || string(resp.Body) != "five hops ok" {
			t.Fatalf("5-hop redirect: resp=%q err=%v", resp.Body, err)
		}
		if sawCookie.Load() {
			t.Fatal("WebClient stored and sent Set-Cookie across hops")
		}

		chainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/0":
				http.Redirect(w, r, "/1", http.StatusFound)
			case "/1":
				http.Redirect(w, r, "/2", http.StatusFound)
			case "/2":
				http.Redirect(w, r, "/3", http.StatusFound)
			case "/3":
				http.Redirect(w, r, "/4", http.StatusFound)
			case "/4":
				http.Redirect(w, r, "/5", http.StatusFound)
			case "/5":
				http.Redirect(w, r, "/6", http.StatusFound)
			default:
				_, _ = io.WriteString(w, "too far")
			}
		}))
		t.Cleanup(chainSrv.Close)

		_, err = client.Fetch(context.Background(), httpclient.WebRequest{URL: chainSrv.URL + "/0"})
		if !errors.Is(err, httpclient.ErrTooManyRedirects) {
			t.Fatalf("6-hop redirect err = %v, want ErrTooManyRedirects", err)
		}
	})

	t.Run("aborts endless or oversized response bodies at the byte cap", func(t *testing.T) {
		t.Parallel()
		stop := make(chan struct{})
		defer close(stop)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			chunk := []byte(strings.Repeat("A", 16<<10))
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}))
		t.Cleanup(srv.Close)

		client := httpclient.NewWebClient(httpclient.WebOptions{
			AllowLoopback: true,
			MaxBodyBytes:  64 << 10,
			Timeout:       2 * time.Second,
		})
		_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: srv.URL})
		if !errors.Is(err, httpclient.ErrBodyTooLarge) {
			t.Fatalf("endless stream err = %v, want ErrBodyTooLarge", err)
		}
	})

	t.Run("cuts off slowloris body drip at the timeout", func(t *testing.T) {
		t.Parallel()
		done := make(chan struct{})
		defer close(done)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("slow"))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-done:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)

		client := httpclient.NewWebClient(httpclient.WebOptions{
			AllowLoopback: true,
			Timeout:       120 * time.Millisecond,
		})
		start := time.Now()
		_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: srv.URL})
		if err == nil {
			t.Fatal("slowloris response succeeded, want timeout error")
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Fatalf("slowloris hung for %s past 120ms timeout", elapsed)
		}
	})
}

func TestWebClientRejectsAndRedactsCredentialsInURLs(t *testing.T) {
	t.Parallel()

	var hit atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/leak-redirect" {
			http.Redirect(w, r, "https://redir_user:redir_secret@public.example/landing", http.StatusFound)
			return
		}
		hit.Store(true)
	}))
	t.Cleanup(srv.Close)

	client := httpclient.NewWebClient(httpclient.WebOptions{
		TLSConfig: tlsConfigForServer(srv),
		LookupAddr: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})

	for _, raw := range []string{
		"https://alice_user:top_secret_pw@public.example/docs",
		"https://bearer_token_only@public.example/docs",
		"https://alice_user:top_secret_pw@bad host/docs",
	} {
		redacted := httpclient.RedactURL(raw)
		for _, secret := range []string{"alice_user", "top_secret_pw", "bearer_token_only"} {
			if strings.Contains(redacted, secret) {
				t.Errorf("RedactURL(%q) = %q still contains %q", raw, redacted, secret)
			}
		}
		_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: raw})
		if err == nil {
			t.Fatalf("Fetch(%q) succeeded, want rejection", raw)
		}
		for _, secret := range []string{"alice_user", "top_secret_pw", "bearer_token_only"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("Fetch error %q leaked credential %q", err.Error(), secret)
			}
		}
	}
	if hit.Load() {
		t.Fatal("request with URL credentials was sent over the network")
	}

	_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: "https://public.example/leak-redirect"})
	if !errors.Is(err, httpclient.ErrCredentialsInURL) {
		t.Fatalf("redirect with credentials err = %v, want ErrCredentialsInURL", err)
	}
	for _, secret := range []string{"redir_user", "redir_secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("redirect error %q leaked credential %q", err.Error(), secret)
		}
	}
}

// The timeout bounds the network, not the person asked about a domain: OnHop
// gets a context without a deadline, and a redirect's answer stops the clock
// without giving the chain a new budget.
func TestWebClientTimeoutDoesNotCountTheHopCheck(t *testing.T) {
	t.Parallel()
	const (
		timeout  = time.Second
		slowHop  = 800 * time.Millisecond // server time before it redirects
		thinking = 1200 * time.Millisecond
	)
	stop := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/headers", func(http.ResponseWriter, *http.Request) { <-stop })
	mux.HandleFunc("/body", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		<-stop
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-stop
	})
	mux.HandleFunc("/to-ok", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusFound) })
	mux.HandleFunc("/to-headers", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slowHop)
		http.Redirect(w, r, "/headers", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Go's HTTP/2 transport reports a canceled context without its cause.
	srv2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request over %s, want HTTP/2", r.Proto)
		}
		mux.ServeHTTP(w, r)
	}))
	srv2.EnableHTTP2 = true
	srv2.StartTLS()
	t.Cleanup(srv2.Close)
	t.Cleanup(func() { close(stop) })

	for _, tc := range []struct {
		name string
		path string
		srv  *httptest.Server
		tls  *tls.Config
		want error
	}{
		{"ok", "/ok", srv, nil, nil},
		{"redirect", "/to-ok", srv, nil, nil},
		{"stalled headers", "/headers", srv, nil, context.DeadlineExceeded},
		{"stalled body", "/body", srv, nil, context.DeadlineExceeded},
		{"stalled events", "/events", srv, nil, context.DeadlineExceeded},
		{"stalled after a redirect", "/to-headers", srv, nil, context.DeadlineExceeded},
		{"HTTP2 ok", "/ok", srv2, tlsConfigForServer(srv2), nil},
		{"HTTP2 stalled headers", "/headers", srv2, tlsConfigForServer(srv2), context.DeadlineExceeded},
		{"HTTP2 stalled body", "/body", srv2, tlsConfigForServer(srv2), context.DeadlineExceeded},
		{"HTTP2 stalled events", "/events", srv2, tlsConfigForServer(srv2), context.DeadlineExceeded},
		{"HTTP2 stalled after a redirect", "/to-headers", srv2, tlsConfigForServer(srv2), context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, Timeout: timeout, TLSConfig: tc.tls})
			var waited time.Duration
			start := time.Now()
			_, err := client.Fetch(context.Background(), httpclient.WebRequest{
				URL:           tc.srv.URL + tc.path,
				OnEventStream: func(_ http.Header, body io.Reader) error { _, err := io.ReadAll(body); return err },
				OnHop: func(ctx context.Context, _ *url.URL, _ bool) error {
					if _, ok := ctx.Deadline(); ok {
						t.Error("the hop check has a deadline")
					}
					time.Sleep(thinking)
					waited += thinking
					return ctx.Err()
				},
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("Fetch = %v, want %v", err, tc.want)
			}
			if network := time.Since(start) - waited; network > timeout+500*time.Millisecond {
				t.Errorf("spent %v outside the hop check, want at most about %v", network, timeout)
			}
		})
	}
}

func TestWebClientTimeoutAndCancelKeepTheirCause(t *testing.T) {
	t.Parallel()
	stalledDNS := httpclient.NewWebClient(httpclient.WebOptions{
		Timeout: 100 * time.Millisecond,
		LookupAddr: func(ctx context.Context, _ string) ([]netip.Addr, error) {
			<-ctx.Done()
			return nil, errors.New("lookup canceled") // all a resolver says
		},
	})
	if _, err := stalledDNS.Fetch(context.Background(), httpclient.WebRequest{URL: "https://stalled.example"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stalled DNS lookup: %v, want a deadline", err)
	}

	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, Timeout: 5 * time.Second})
	if _, err := client.Fetch(ctx, httpclient.WebRequest{URL: srv.URL}); !errors.Is(err, context.Canceled) {
		t.Errorf("caller cancel: %v, want context.Canceled", err)
	}
}

// localhost is often ::1 first, and a server that listens on 127.0.0.1 alone is
// still there.
func TestWebClientTriesEveryAddressOfAHost(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("here")) }))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	v6, v4 := netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")
	for name, tc := range map[string]struct {
		addrs  []netip.Addr
		dialed string
		err    string
	}{
		"the second one answers": {[]netip.Addr{v6, v4}, "[::1] 127.0.0.1", ""},
		"the first one answers":  {[]netip.Addr{v4, v6}, "127.0.0.1", ""},
		"none answers":           {[]netip.Addr{v6, v6}, "[::1] [::1]", "refused 1"},
		"one is not allowed":     {[]netip.Addr{v4, netip.MustParseAddr("10.0.0.1")}, "", "10.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var dialed []string
			client := httpclient.NewWebClient(httpclient.WebOptions{
				AllowLoopback: true,
				LookupAddr:    func(context.Context, string) ([]netip.Addr, error) { return tc.addrs, nil },
				DialContext: func(ctx context.Context, network, ipPort string) (net.Conn, error) {
					dialed = append(dialed, strings.TrimSuffix(ipPort, ":"+port))
					if !strings.HasPrefix(ipPort, "127.") {
						return nil, fmt.Errorf("refused %d", len(dialed))
					}
					return (&net.Dialer{}).DialContext(ctx, network, ipPort)
				},
			})
			res, err := client.Fetch(t.Context(), httpclient.WebRequest{URL: "http://localhost:" + port})
			switch {
			case tc.err != "":
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err = %v, want %q", err, tc.err)
				}
			case err != nil || string(res.Body) != "here":
				t.Errorf("answer = %q, %v", res.Body, err)
			}
			if got := strings.Join(dialed, " "); got != tc.dialed {
				t.Errorf("dialed %q, want %q", got, tc.dialed)
			}
		})
	}
}
