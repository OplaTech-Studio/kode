// Package signin takes the user to a sign-in page in their browser and the
// answer of that page back to kode (OAuth 2.1 with PKCE and a loopback redirect).
package signin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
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
	// patience is how long the user may take on the sign-in page.
	patience     = 5 * time.Minute
	callbackPath = "/callback"
	answerPage   = `<!doctype html><meta charset="utf-8"><title>kode</title><p>kode has the answer. You can close this page and go back to the terminal.`
)

// Attempt is one trip of the user to the sign-in page.
type Attempt struct {
	Redirect        string // where the page has to send the browser
	state, verifier string
}

// Page is the address of the sign-in page for the attempt; more holds the
// parameters that not every server wants.
func (a Attempt) Page(authorizeURL, clientID string, more map[string]string) (string, error) {
	u, err := url.Parse(authorizeURL)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(a.verifier))
	q := u.Query()
	for k, v := range more {
		if v != "" {
			q.Set(k, v)
		}
	}
	for k, v := range map[string]string{
		"response_type": "code", "client_id": clientID, "redirect_uri": a.Redirect, "state": a.state,
		"code_challenge": base64.RawURLEncoding.EncodeToString(hash[:]), "code_challenge_method": "S256",
	} {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Visit opens the page whose address page returns for the attempt and waits for
// its answer at port, or at a free one for 0.
func Visit(ctx context.Context, port int, page func(Attempt) (string, error), open func(context.Context, string)) (Attempt, url.Values, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, patience, fmt.Errorf("no answer from the sign-in page within %s", patience))
	defer cancel()
	attempt := Attempt{state: rand.Text(), verifier: rand.Text() + rand.Text()}
	l, err := listen(ctx, port, attempt.state)
	if err != nil {
		return attempt, nil, err
	}
	defer l.close(ctx)
	attempt.Redirect = "http://" + l.host + callbackPath
	address, err := page(attempt)
	if err != nil {
		return attempt, nil, err
	}
	open(ctx, address)
	select {
	case <-ctx.Done():
		return attempt, nil, context.Cause(ctx)
	case answer := <-l.got:
		return attempt, answer, nil
	}
}

// Code takes the code out of the answer of the sign-in page.
func Code(answer url.Values) (string, error) {
	if code := answer.Get("error"); code != "" {
		return "", fmt.Errorf("the sign-in page answers %s %s", code, answer.Get("error_description"))
	}
	code := answer.Get("code")
	if code == "" {
		return "", errors.New("the sign-in page answers without a code")
	}
	return code, nil
}

// listener waits on this machine for the browser to come back from the sign-in
// page.
type listener struct {
	got chan url.Values // the parameters of the answer

	server *http.Server
	host   string

	mu    sync.Mutex
	state string // that the answer must have; empty when none is awaited
}

func listen(ctx context.Context, port int, state string) (*listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("wait for the browser: %w", err)
	}
	l := &listener{host: ln.Addr().String(), state: state, got: make(chan url.Values, 1)}
	l.server = &http.Server{Handler: l, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		defer crash.Recover()
		_ = l.server.Serve(ln) // always ErrServerClosed
	}()
	return l, nil
}

// accept reports whether state is the awaited one, and awaits no other then.
func (l *listener) accept(state string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(l.state)) != 1 {
		return false
	}
	l.state = ""
	return true
}

// close lets a browser that is being answered finish first.
func (l *listener) close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = l.server.Shutdown(ctx)
	_ = l.server.Close()
}

// ServeHTTP takes the first answer that has the state of the attempt. Any page
// the user has open can send requests here, so all others change nothing.
func (l *listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	l.got <- q
}
