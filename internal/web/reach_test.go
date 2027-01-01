package web

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// The address that people open is asked as a browser does it, and what is wrong is told apart.
func TestWhatIsBetweenTheAddressAndKode(t *testing.T) {
	t.Parallel()
	other := newRig(t)
	passOn := func(to http.Handler, host string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			req.Host = host
			to.ServeHTTP(w, req)
		})
	}
	always := func(h http.Handler) func(http.Handler) http.Handler {
		return func(http.Handler) http.Handler { return h }
	}
	for name, tc := range map[string]struct {
		front  func(here http.Handler) http.Handler
		plain  bool // without HTTPS
		secure bool
		says   string
	}{
		"it leads here":         {front: func(here http.Handler) http.Handler { return passOn(here, public) }, secure: true},
		"the Host is not there": {front: func(here http.Handler) http.Handler { return passOn(here, "backend:7717") }, secure: true, says: "Host header"},
		"nothing behind it":     {front: always(&httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.Out.URL.Scheme, p.Out.URL.Host = "http", "127.0.0.1:1" }, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }}), secure: true, says: "HTTP 502"},
		"a page of its own":     {front: always(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<h1>Welcome")) })), secure: true, says: "something else"},
		"a sign-in in front":    {front: always(http.RedirectHandler("https://sign-in.example.com", http.StatusFound)), secure: true, says: "HTTP 302"},
		"another kode":          {front: always(passOn(other.Server, public)), secure: true, says: "another kode"},
		"no HTTPS":              {front: func(here http.Handler) http.Handler { return passOn(here, public) }, plain: true, says: "HTTP"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			front := httptest.NewUnstartedServer(tc.front(r.Server))
			if tc.plain {
				front.Start()
			} else {
				front.StartTLS()
			}
			defer front.Close()
			r.opts.Client = httpclient.New(httpclient.WithTransport(front.Client().Transport))
			secure, err := r.Reach(t.Context(), "https://"+front.Listener.Addr().String()+"/")
			if secure != tc.secure || (err == nil) != (tc.says == "") || err != nil && !strings.Contains(err.Error(), tc.says) {
				t.Errorf("secure %v, %v; want %v, %q", secure, err, tc.secure, tc.says)
			}
		})
	}
}

// An address in a private network may do without HTTPS, and then nobody says that it has it.
func TestAnAddressWithoutHTTPS(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.Host = local
		r.ServeHTTP(w, req)
	}))
	defer front.Close()
	r.opts.Client = httpclient.New()
	if secure, err := r.Reach(t.Context(), front.URL+"/"); secure || err != nil {
		t.Errorf("secure %v, %v", secure, err)
	}
	for address, plain := range map[string]bool{"http://10.0.0.7:7717": true, "HTTP://localhost": true, "https://kode.example.com": false, "http://kode.example.com": false, "": false} {
		if IsPlain(address) != plain {
			t.Errorf("%q is plain: %v", address, !plain)
		}
	}
}
