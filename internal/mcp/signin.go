package mcp

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// signInPatience is how long the user may take on the sign-in page.
	signInPatience = 5 * time.Minute
	callbackPath   = "/callback"
	// renewalPatience is how long the end of a session waits for a renewal.
	renewalPatience = 5 * time.Second
	answerPage      = `<!doctype html><meta charset="utf-8"><title>kode</title><p>kode has the answer. You can close this page and go back to the terminal.`
)

// SignInApprover asks the user before kode opens a sign-in page.
type SignInApprover interface {
	CanAnswer() bool
	ApproveMCPSignIn(ctx context.Context, req ui.MCPSignInPrompt) (bool, error)
}

// signInNeeded is the error of a request that only the user can help.
type signInNeeded struct{ server, why string }

func (e signInNeeded) Error() string {
	return fmt.Sprintf("%s; run /mcp login %s", e.why, e.server)
}

// takesSignIn reports whether srv can be signed in to: one with a key of its own
// cannot, and without a home there is no place for the tokens.
func (m *Manager) takesSignIn(srv *managedServer) bool {
	return srv.cfg.IsHTTP() && srv.cfg.APIKeyEnv == "" && m.trustPath(srv) != ""
}

func (m *Manager) tokensPath(srv *managedServer) string {
	return config.MCPTokensPath(m.trustPath(srv), srv.name)
}

// oauthWeb returns a client for the places that srv signs users in at. They may
// be as close to this machine as srv is, not closer: of the guards, from the
// strictest on, the first that lets srv itself through holds for them.
func (m *Manager) oauthWeb(ctx context.Context, srv *managedServer) (oauthWeb, error) {
	ctx, cancel := context.WithTimeout(ctx, srv.cfg.EffectiveTimeout())
	defer cancel()
	own := webOptions(m.opts.HTTPTransport, srv.cfg.URL, srv.cfg.EffectiveTimeout(), !srv.source.IsProject(), maxOAuthReplyBytes)
	internet, network := own, own
	internet.AllowPrivate, internet.AllowLoopback = false, false
	network.NoLoopback = true
	var err error
	for _, opts := range []httpclient.WebOptions{internet, network, own} {
		web := httpclient.NewWebClient(opts)
		var server *url.URL
		if server, err = web.CheckURL(ctx, srv.cfg.URL); err == nil {
			return oauthWeb{web: web, server: server}, nil
		}
	}
	return oauthWeb{}, err
}

// endOfSignIn are the refusals of a refresh token that no later try changes. The
// last one is GitHub's.
var endOfSignIn = []string{"invalid_grant", "invalid_client", "bad_refresh_token"}

// tokenSource gives the requests to a server the token of the user's sign-in.
// The file is read each time, so what another session does to it counts here.
type tokenSource struct {
	m   *Manager
	srv *managedServer
}

// token returns the access token to send, or "" when there is none. refused is
// one that the server did not take.
func (s tokenSource) token(ctx context.Context, refused string) (string, error) {
	path := s.m.tokensPath(s.srv)
	t, err := config.LoadMCPTokens(path, s.srv.defDigest)
	if err != nil || t.AccessToken.IsEmpty() {
		return "", err
	}
	if fresh(t, refused) {
		return s.use(t), nil
	}
	// The caller may give up while another session has the lock, or while the
	// sign-in server takes its time. What that answers has to be kept even then.
	type outcome struct {
		token string
		err   error
	}
	done := make(chan outcome, 1)
	if !s.m.keepRunning(func() {
		token, err := s.renew(ctx, path, refused)
		done <- outcome{token, err}
	}) {
		return "", errClientClosed
	}
	select {
	case got := <-done:
		return got.token, got.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// renew trades the refresh token at path for new tokens. Once it is sent, ctx
// does not stop it: the server may have used it up already.
func (s tokenSource) renew(ctx context.Context, path, refused string) (string, error) {
	// One refresh at a time: a refresh token often works only once.
	unlock, err := config.LockFile(path)
	if err != nil {
		return "", err
	}
	defer unlock()
	t, err := config.LoadMCPTokens(path, s.srv.defDigest)
	if err != nil || t.AccessToken.IsEmpty() || ctx.Err() != nil {
		return "", errors.Join(err, ctx.Err())
	}
	if fresh(t, refused) {
		return s.use(t), nil
	}
	s.use(t) // what follows may quote it
	if !t.RefreshToken.IsEmpty() {
		web, err := s.m.oauthWeb(ctx, s.srv)
		if err != nil {
			return "", err
		}
		next, err := web.refresh(context.WithoutCancel(ctx), t)
		if err == nil {
			token := s.use(next)
			return token, config.SaveMCPTokens(path, next)
		}
		var refusal *oauthRefusal
		if !errors.As(err, &refusal) || !slices.Contains(endOfSignIn, refusal.Code) {
			return "", fmt.Errorf("renew the sign-in: %w", err)
		}
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("delete the MCP sign-in: %w", err)
	}
	return "", nil
}

func fresh(t config.MCPTokens, refused string) bool {
	return t.AccessToken.Value() != refused && (t.RenewAt.IsZero() || time.Now().Before(t.RenewAt))
}

// use returns the access token of t after making sure that what the server says
// never shows it or its like.
func (s tokenSource) use(t config.MCPTokens) string {
	s.srv.hide(t)
	return t.AccessToken.Value()
}

// hide keeps the secrets of t, as they are and as they are sent, out of what srv
// says from now on.
func (srv *managedServer) hide(t config.MCPTokens) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	given := slices.Clone(srv.given) // others read the old one
	for _, secret := range []config.Secret{t.AccessToken, t.RefreshToken, t.ClientSecret} {
		for _, form := range []string{secret.Value(), url.QueryEscape(secret.Value())} {
			if form != "" && !slices.Contains(given, form) {
				given = append(given, form)
			}
		}
	}
	if !t.ClientSecret.IsEmpty() {
		given = append(given, basicAuth(t))
	}
	slices.SortFunc(given, func(a, b string) int { return cmp.Compare(len(b), len(a)) }) // one may be part of another
	srv.given = slices.Compact(given)
}

// refusedFor is the error for an answer that asks for a sign-in, or for one that
// covers more. What the server says about it is kept for that sign-in.
func (s tokenSource) refusedFor(status int, h http.Header) error {
	c := parseChallenge(h)
	if status == http.StatusForbidden && !c.missing {
		return nil
	}
	why := "the MCP server wants a sign-in"
	if c.missing {
		why = "the sign-in to the MCP server does not cover this"
		if t, err := config.LoadMCPTokens(s.m.tokensPath(s.srv), s.srv.defDigest); err == nil {
			c.scope = mergeScopes(c.scope, t.Scope)
		}
	}
	s.srv.mu.Lock()
	s.srv.challenge = c
	s.srv.mu.Unlock()
	return signInNeeded{s.srv.name, why}
}

// Login signs the user in to server name in their browser and connects it.
func (m *Manager) Login(ctx context.Context, name string) (string, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return "", err
	}
	if !m.takesSignIn(srv) {
		return "", fmt.Errorf("MCP server %q has no sign-in: that is for HTTP servers without api_key_env", srv.name)
	}
	if err := srv.usable(); err != nil {
		return "", err
	}
	approver, ok := m.opts.Approver.(SignInApprover)
	if !ok || !approver.CanAnswer() || m.opts.OpenSignIn == nil {
		return "", errors.New("signing in to an MCP server needs an interactive terminal")
	}
	t, err := m.signIn(ctx, srv, approver)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		return "", fmt.Errorf("sign in to MCP server %s: %s", srv.name, ui.ClipOneLine(m.scrubFrom(srv, err.Error()), 300))
	}
	if t.AccessToken.IsEmpty() {
		return "sign-in declined for MCP server " + srv.name, nil
	}
	if err := m.saveTokens(srv, t); err != nil {
		return "", err
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("signed in to MCP server %s, but connecting failed: %s", srv.name, m.scrubAndSafe(err.Error(), 200))
	}
	return fmt.Sprintf("✓ signed in to MCP server %s (%d tool(s); run /clear to expose new tools in this session)", srv.name, len(m.snapshotServerStatus(srv).Tools)), nil
}

// keepRunning runs task, which Close waits for. It reports false once m is closed.
func (m *Manager) keepRunning(task func()) bool {
	m.mu.Lock() // see Close
	defer m.mu.Unlock()
	if m.closed.Load() {
		return false
	}
	m.renewals.Go(func() {
		defer crash.Recover()
		task()
	})
	return true
}

// awaitRenewals gives the renewals under way some time: tokens that arrive after
// the end of the process are lost, and the sign-in with them.
func (m *Manager) awaitRenewals() {
	saved := make(chan struct{})
	go func() {
		defer crash.Recover()
		m.renewals.Wait()
		close(saved)
	}()
	select {
	case <-saved:
	case <-time.After(renewalPatience):
	}
}

func (m *Manager) saveTokens(srv *managedServer, t config.MCPTokens) error {
	path := m.tokensPath(srv)
	unlock, err := config.LockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	// With the lock, so that a revocation either shows here or deletes what is
	// saved now.
	if err := m.heedRevocation(srv); err != nil {
		return err
	}
	return config.SaveMCPTokens(path, t)
}

// Logout forgets the sign-in to server name.
func (m *Manager) Logout(name string) (string, error) {
	srv, unknown := m.findServer(name)
	var paths []string
	if unknown == nil {
		paths = append(paths, m.tokensPath(srv))
	} else if name = strings.TrimSpace(name); m != nil && config.ValidateMCPServerName(name) == nil {
		// A server that is configured no more may have left tokens behind.
		paths = append(paths, config.MCPTokensPath(m.globalTrustPath, name), config.MCPTokensPath(m.projectTrustPath, name))
	}
	had := false
	for _, path := range paths {
		deleted, err := deleteTokens(path)
		if err != nil {
			return "", err
		}
		had = had || deleted
	}
	switch {
	case !had && unknown != nil:
		return "", unknown
	case !had:
		return "not signed in to MCP server " + srv.name, nil
	case unknown == nil:
		name = srv.name
		m.disconnectServer(srv, ConnDisconnected, "")
	}
	return fmt.Sprintf("signed out of MCP server %s (its tokens are deleted here; the sign-in server may still list kode among your applications)", name), nil
}

// deleteTokens reports whether there were any at path.
func deleteTokens(path string) (bool, error) {
	if _, err := os.Lstat(filepath.Dir(path)); path == "" || errors.Is(err, fs.ErrNotExist) {
		return false, nil // nobody ever signed in
	}
	unlock, err := config.LockFile(path) // a refresh in flight would write them again
	if err != nil {
		return false, err
	}
	defer unlock()
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("delete the MCP sign-in: %w", err)
	}
	return true, nil
}

// signIn returns empty tokens when the user does not want to.
func (m *Manager) signIn(ctx context.Context, srv *managedServer, approver SignInApprover) (config.MCPTokens, error) {
	none := config.MCPTokens{}
	web, err := m.oauthWeb(ctx, srv)
	if err != nil {
		return none, err
	}
	srv.mu.Lock()
	asked := srv.challenge
	srv.mu.Unlock()
	place, err := web.find(ctx, asked)
	if err != nil {
		return none, err
	}
	page, err := plainURL(place.AuthorizeURL)
	if err != nil {
		return none, err
	}
	others := []string{place.TokenURL}
	if srv.cfg.OAuth.ClientID == "" {
		others = append(others, place.RegisterURL)
	}
	approved, err := approver.ApproveMCPSignIn(ctx, ui.MCPSignInPrompt{
		Server: srv.name, Project: srv.source.IsProject(), Page: origin(page) + page.EscapedPath(), Others: otherOrigins(page, others),
		TokenFor: httpclient.RedactURL(srv.cfg.URL), Scope: place.scope, ClientID: srv.cfg.OAuth.ClientID,
	})
	if err != nil || !approved {
		return none, err
	}

	ctx, cancel := context.WithTimeoutCause(ctx, signInPatience, fmt.Errorf("no answer from the sign-in page within %s", signInPatience))
	defer cancel()
	answers, err := awaitAnswer(ctx, srv.cfg.OAuth.CallbackPort)
	if err != nil {
		return none, err
	}
	defer answers.close(ctx)
	t, err := web.register(ctx, place, srv.cfg.OAuth.ClientID, answers.redirect())
	if err != nil {
		return none, err
	}
	srv.hide(t)
	t.DefinitionSHA256 = srv.defDigest
	attempt := newSignInAttempt(answers.redirect())
	address, err := attempt.page(place, t.ClientID)
	if err != nil {
		return none, err
	}
	answers.expect(attempt.state)
	m.opts.OpenSignIn(ctx, address)

	select {
	case <-ctx.Done():
		return none, context.Cause(ctx)
	case got := <-answers.got:
		code, err := codeIn(got, place.signInServer)
		if err != nil {
			return none, err
		}
		if t, err = web.redeem(ctx, t, attempt, code); err != nil {
			return none, err
		}
		tokenSource{m, srv}.use(t)
		return t, nil
	}
}

// otherOrigins lists where addresses are, apart from page.
func otherOrigins(page *url.URL, addresses []string) string {
	var others []string
	for _, address := range addresses {
		u, err := url.Parse(address)
		if err == nil && address != "" && origin(u) != origin(page) && !slices.Contains(others, origin(u)) {
			others = append(others, origin(u))
		}
	}
	return strings.Join(others, ", ")
}

// codeIn takes the code out of the answer of the sign-in page.
func codeIn(answer url.Values, from signInServer) (string, error) {
	// Who answers must be who was asked, or a code meant for one server is
	// given away to another.
	if iss := answer.Get("iss"); iss != from.Issuer && (iss != "" || from.SendsIssuer) {
		return "", fmt.Errorf("the answer is from %q, not from the sign-in server %q", ui.ClipOneLine(iss, 160), ui.ClipOneLine(from.Issuer, 160))
	}
	if code := answer.Get("error"); code != "" {
		return "", fmt.Errorf("the sign-in page answers %s %s", code, answer.Get("error_description"))
	}
	code := answer.Get("code")
	if code == "" {
		return "", errors.New("the sign-in page answers without a code")
	}
	return code, nil
}

// answerListener waits on this machine for the browser to come back from the
// sign-in page.
type answerListener struct {
	server *http.Server
	host   string
	got    chan url.Values

	mu    sync.Mutex
	state string // that the answer must have; empty when none is awaited
}

func awaitAnswer(ctx context.Context, port int) (*answerListener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("wait for the browser: %w", err)
	}
	l := &answerListener{host: ln.Addr().String(), got: make(chan url.Values, 1)}
	l.server = &http.Server{Handler: l, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		defer crash.Recover()
		_ = l.server.Serve(ln) // always ErrServerClosed
	}()
	return l, nil
}

func (l *answerListener) redirect() string { return "http://" + l.host + callbackPath }

func (l *answerListener) expect(state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = state
}

// accept reports whether state is the awaited one, and awaits no other then.
func (l *answerListener) accept(state string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(l.state)) != 1 {
		return false
	}
	l.state = ""
	return true
}

// close lets a browser that is being answered finish first.
func (l *answerListener) close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = l.server.Shutdown(ctx)
	_ = l.server.Close()
}

// ServeHTTP takes the first answer that has the state of the attempt. Any page
// the user has open can send requests here, so all others change nothing.
func (l *answerListener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

// signInSummary is what /mcp says about the sign-in to srv.
func (m *Manager) signInSummary(srv *managedServer) string {
	if !m.takesSignIn(srv) {
		return ""
	}
	t, err := config.LoadMCPTokens(m.tokensPath(srv), srv.defDigest)
	if err != nil || t.AccessToken.IsEmpty() {
		return ""
	}
	return strings.TrimSpace("signed in " + ui.ClipOneLine(t.Scope, 120))
}
