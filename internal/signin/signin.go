// Package signin takes the user to a sign-in page in their browser and the
// answer of that page back to kode (OAuth 2.1 with PKCE and a loopback redirect).
package signin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	callbackPath = "/callback"
	answerPage   = `<!doctype html><meta charset="utf-8"><title>kode</title><p>kode has the answer. You can close this page and go back to the terminal.`
)

// Attempt is one trip of the user to the sign-in page.
type Attempt struct {
	State, Verifier, Redirect string
}

// NewAttempt makes the secrets of an attempt that comes back to redirect.
func NewAttempt(redirect string) Attempt {
	return Attempt{State: rand.Text(), Verifier: rand.Text() + rand.Text(), Redirect: redirect}
}

// Page is the address of the sign-in page for the attempt; more holds the
// parameters that not every server wants.
func (a Attempt) Page(authorizeURL, clientID string, more map[string]string) (string, error) {
	u, err := url.Parse(authorizeURL)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(a.Verifier))
	q := u.Query()
	for k, v := range more {
		if v != "" {
			q.Set(k, v)
		}
	}
	for k, v := range map[string]string{
		"response_type": "code", "client_id": clientID, "redirect_uri": a.Redirect, "state": a.State,
		"code_challenge": base64.RawURLEncoding.EncodeToString(hash[:]), "code_challenge_method": "S256",
	} {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Listener waits on this machine for the browser to come back from the sign-in
// page.
type Listener struct {
	// Got has the parameters of the answer once it is there.
	Got chan url.Values

	server *http.Server
	host   string

	mu    sync.Mutex
	state string // that the answer must have; empty when none is awaited
}

// Listen waits at port, or at a free one for 0.
func Listen(ctx context.Context, port int) (*Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("wait for the browser: %w", err)
	}
	l := &Listener{host: ln.Addr().String(), Got: make(chan url.Values, 1)}
	l.server = &http.Server{Handler: l, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		defer crash.Recover()
		_ = l.server.Serve(ln) // always ErrServerClosed
	}()
	return l, nil
}

// Redirect is the address the sign-in page has to send the browser to.
func (l *Listener) Redirect() string { return "http://" + l.host + callbackPath }

// Expect lets the answer with state in.
func (l *Listener) Expect(state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = state
}

// accept reports whether state is the awaited one, and awaits no other then.
func (l *Listener) accept(state string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(l.state)) != 1 {
		return false
	}
	l.state = ""
	return true
}

// Close lets a browser that is being answered finish first.
func (l *Listener) Close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = l.server.Shutdown(ctx)
	_ = l.server.Close()
}

// ServeHTTP takes the first answer that has the state of the attempt. Any page
// the user has open can send requests here, so all others change nothing.
func (l *Listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Connection", "close")
	if r.Method != http.MethodGet || r.Host != l.host || r.URL.Path != callbackPath {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	if !l.accept(q.Get("state")) {
		http.Error(w, "kode is not waiting for this answer", http.StatusBadRequest)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, answerPage)
	l.Got <- q
}
