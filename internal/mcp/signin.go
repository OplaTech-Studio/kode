package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// renewalPatience is how long the end of a session waits for a renewal.
	renewalPatience = 5 * time.Second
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
	return srv.cfg.IsHTTP() && srv.cfg.APIKeyEnv == "" && !srv.cfg.SendsAuthorization() && m.trustPath(srv) != ""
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
	address := srv.cfg.Filled().URL
	own := webOptions(m.opts.HTTPTransport, address, srv.cfg.EffectiveTimeout(), !srv.source.IsProject(), maxOAuthReplyBytes)
	internet, network := own, own
	internet.AllowPrivate, internet.AllowLoopback = false, false
	network.NoLoopback = true
	var err error
	for _, opts := range []httpclient.WebOptions{internet, network, own} {
		web := httpclient.NewWebClient(opts)
		var server *url.URL
		if server, err = web.CheckURL(ctx, address); err == nil {
			return oauthWeb{
				Web:    signin.Web{Client: web, UserAgent: mcpHTTPUserAgent},
				server: server,
				scrub:  func(s string) string { return m.scrubFrom(srv, s) },
			}, nil
		}
	}
	return oauthWeb{}, err
}

// signInOf is where the sign-in to srv is kept.
func (m *Manager) signInOf(srv *managedServer) signin.Store {
	return signin.Store{
		Path: m.tokensPath(srv), Definition: srv.defDigest, Saw: srv.hide,
		Web: func(ctx context.Context) (signin.Web, error) {
			web, err := m.oauthWeb(ctx, srv)
			return web.Web, err
		},
	}
}

// tokenSource gives the requests to a server the token of the user's sign-in.
type tokenSource struct {
	m   *Manager
	srv *managedServer
}

// token returns the access token to send, or "" when there is none. refused is
// one that the server did not take.
func (s tokenSource) token(ctx context.Context, refused string) (string, error) {
	store := s.m.signInOf(s.srv)
	token, ok, err := store.Token(refused)
	if ok || err != nil {
		return token, err
	}
	// The caller may give up while another session has the lock, or while the
	// sign-in server takes its time. What that answers has to be kept even then.
	type outcome struct {
		token string
		err   error
	}
	done := make(chan outcome, 1)
	if !s.m.keepRunning(func() {
		token, err := store.Renew(ctx, refused)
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

// atHand is what token returns when nothing has to be renewed for it, and otherwise not ok.
func (s tokenSource) atHand() (token string, ok bool) {
	token, ok, err := s.m.signInOf(s.srv).Token("")
	return token, ok && err == nil
}

// hide keeps the secrets of t, as they are and as they are sent, out of what srv
// says from now on.
func (srv *managedServer) hide(t config.SignIn) {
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
		given = append(given, signin.BasicAuth(t))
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
		if t, err := config.LoadSignIn(s.m.tokensPath(s.srv), s.srv.defDigest); err == nil {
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
		return "", fmt.Errorf("sign in to MCP server %s: %s", srv.name, m.scrubFromAndSafe(srv, err.Error(), 300))
	}
	if t.AccessToken.IsEmpty() {
		return "sign-in declined for MCP server " + srv.name, nil
	}
	if err := m.saveTokens(srv, t); err != nil {
		return "", err
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("signed in to MCP server %s, but connecting failed: %s", srv.name, m.scrubFromAndSafe(srv, err.Error(), 200))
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

func (m *Manager) saveTokens(srv *managedServer, t config.SignIn) error {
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
	return config.SaveSignIn(path, t)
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
		_, deleted, err := signin.Forget(path)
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
		m.disconnectServer(srv, ConnDisconnected)
	}
	return fmt.Sprintf("signed out of MCP server %s (its tokens are deleted here; the sign-in server may still list kode among your applications)", name), nil
}

// signIn returns empty tokens when the user does not want to.
func (m *Manager) signIn(ctx context.Context, srv *managedServer, approver SignInApprover) (config.SignIn, error) {
	none := config.SignIn{}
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
	page, err := signin.PlainURL(place.AuthorizeURL)
	if err != nil {
		return none, err
	}
	others := []string{place.TokenURL}
	if srv.cfg.OAuth.ClientID == "" {
		others = append(others, place.RegisterURL)
	}
	approved, err := approver.ApproveMCPSignIn(ctx, ui.MCPSignInPrompt{
		Server: srv.name, Project: srv.source.IsProject(), Page: origin(page) + page.EscapedPath(), Others: otherOrigins(page, others),
		TokenFor: httpclient.RedactURL(srv.cfg.URL), Scope: m.scrubFrom(srv, place.scope), ClientID: srv.cfg.OAuth.ClientID,
	})
	if err != nil || !approved {
		return none, err
	}

	var t config.SignIn
	attempt, answer, err := signin.Visit(ctx, srv.cfg.OAuth.CallbackPort, func(a signin.Attempt) (string, error) {
		var err error
		if t, err = web.register(ctx, place, srv.cfg.OAuth.ClientID, a.Redirect); err != nil {
			return "", err
		}
		srv.hide(t)
		t.DefinitionSHA256 = srv.defDigest
		return a.Page(place.AuthorizeURL, t.ClientID, map[string]string{"resource": place.resource, "scope": place.scope})
	}, m.opts.OpenSignIn)
	if err != nil {
		return none, err
	}
	code, err := codeIn(answer, place.signInServer, web.scrub)
	if err != nil {
		return none, err
	}
	if t, err = web.Redeem(ctx, t, attempt, code); err != nil {
		return none, err
	}
	srv.hide(t)
	return t, nil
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
func codeIn(answer url.Values, from signInServer, scrub func(string) string) (string, error) {
	// Who answers must be who was asked, or a code meant for one server is
	// given away to another.
	if iss := answer.Get("iss"); iss != from.Issuer && (iss != "" || from.SendsIssuer) {
		return "", fmt.Errorf("the answer is from %q, not from the sign-in server %q",
			ui.ClipOneLine(applyScrub(scrub, iss), 160),
			ui.ClipOneLine(applyScrub(scrub, from.Issuer), 160))
	}
	return signin.Code(answer)
}

// signInSummary is what /mcp says about the sign-in to srv.
func (m *Manager) signInSummary(srv *managedServer) string {
	if !m.takesSignIn(srv) {
		return ""
	}
	t, err := config.LoadSignIn(m.tokensPath(srv), srv.defDigest)
	if err != nil || t.AccessToken.IsEmpty() {
		return ""
	}
	srv.hide(t)
	return strings.TrimSpace("signed in " + m.scrubFromAndSafe(srv, t.Scope, 120))
}
