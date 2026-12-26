package mcp_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// oauthSite is an MCP server and the sign-in server it sends its users to, which
// is as strict as the standards let it be: codes and refresh tokens work once,
// and a second use of one ends the sign-in.
type oauthSite struct {
	mcpURL, issuer string

	mu        sync.Mutex
	resource  map[string]any // metadata of the MCP server; nil for none
	server    map[string]any // metadata of the sign-in server
	lifetime  any            // expires_in
	secret    string         // given to every client that registers
	auth      string         // how that has to be sent
	answer    func(q url.Values)
	refresh   int // status that refreshes fail with; 0 for none
	oauthErr  string
	need      string            // scope a tool call needs
	noRenewal bool              // no refresh tokens
	oneToken  bool              // the refresh token stays the same
	metaPath  string            // of the MCP server's metadata, when only a refusal names it
	renewed   func()            // runs before the answer to a renewal that worked
	replies   map[string]string // of the MCP server, by method; TOKEN is the one it was sent, "!" begins an error

	seq      int
	codes    map[string]url.Values // the request each was given for
	access   map[string]string     // valid access tokens and their scope
	renewals map[string]string     // valid refresh tokens and their scope
	log      []string              // "register", "authorize", "code", "refresh"
	lastAuth url.Values            // of the authorize request
	lastReg  map[string]any
	reused   bool
}

func newOAuthSite(t *testing.T) *oauthSite {
	t.Helper()
	s := &oauthSite{lifetime: 3600, codes: map[string]url.Values{}, access: map[string]string{}, renewals: map[string]string{}}
	signIn := httptest.NewServer(http.HandlerFunc(s.serveSignIn))
	t.Cleanup(signIn.Close)
	api := httptest.NewServer(http.HandlerFunc(s.serveMCP))
	t.Cleanup(api.Close)
	s.mcpURL, s.issuer = api.URL+"/v1/mcp", signIn.URL+"/tenant"
	s.resource = map[string]any{"resource": s.mcpURL, "authorization_servers": []string{s.issuer}, "scopes_supported": []string{"read", "write"}}
	s.server = map[string]any{
		"issuer": s.issuer, "authorization_endpoint": s.issuer + "/authorize?tenant=1", "token_endpoint": s.issuer + "/token",
		"registration_endpoint": s.issuer + "/register", "code_challenge_methods_supported": []string{"plain", "S256"},
		"authorization_response_iss_parameter_supported": true, "scopes_supported": []string{"offline_access"},
	}
	return s
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *oauthSite) serveMCP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case s.metaPath:
		reply(w, http.StatusOK, s.resource)
		return
	case "/.well-known/oauth-protected-resource/v1/mcp":
		if s.resource != nil && s.metaPath == "" {
			reply(w, http.StatusOK, s.resource)
			return
		}
		http.NotFound(w, r)
		return
	case "/.well-known/oauth-authorization-server":
		if s.resource["authorization_servers"] == nil {
			reply(w, http.StatusOK, s.server)
			return
		}
		http.NotFound(w, r)
		return
	case "/v1/mcp":
	default:
		http.NotFound(w, r)
		return
	}
	scope, ok := s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		hint := `Bearer realm="x", error="invalid_token"`
		if s.metaPath != "" {
			hint += `, resource_metadata="` + strings.TrimSuffix(s.mcpURL, "/v1/mcp") + s.metaPath + `", scope="read"`
		}
		w.Header().Set("WWW-Authenticate", hint)
		reply(w, http.StatusUnauthorized, map[string]string{"error": "no token"})
		return
	}
	var msg httpMessage
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &msg)
	if msg.Method == "tools/call" && s.need != "" && !slices.Contains(strings.Fields(scope), s.need) {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+s.need+`"`)
		reply(w, http.StatusForbidden, map[string]string{})
		return
	}
	// The result repeats the token, as a debugging tool might.
	echo := strings.Replace(textResult, "found it", "found it "+r.Header.Get("Authorization"), 1)
	result, known := map[string]string{"initialize": initResult, "tools/list": lookupList, "tools/call": echo}[msg.Method]
	if other, ok := s.replies[msg.Method]; ok {
		result, known = strings.ReplaceAll(other, "TOKEN", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), true
	}
	if !known {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if why, failed := strings.CutPrefix(result, "!"); failed {
		_, _ = io.WriteString(w, rpcFailure(msg.ID, why))
		return
	}
	_, _ = io.WriteString(w, rpcResult(msg.ID, result))
}

func (s *oauthSite) serveSignIn(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/oauth-authorization-server/tenant":
		reply(w, http.StatusOK, s.server)
	case "/tenant/register":
		s.lastReg = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&s.lastReg)
		s.log = append(s.log, "register")
		res := map[string]any{"client_id": fmt.Sprintf("client-%d", s.next())}
		if s.secret != "" {
			res["client_secret"], res["token_endpoint_auth_method"] = s.secret, s.auth
		}
		reply(w, http.StatusCreated, res)
	case "/tenant/authorize":
		s.log = append(s.log, "authorize")
		q := r.URL.Query()
		s.lastAuth = q
		code := fmt.Sprintf("code-%d", s.next())
		s.codes[code] = q
		back := url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {s.issuer}}
		if s.answer != nil {
			s.answer(back)
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	case "/tenant/token":
		s.serveToken(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *oauthSite) next() int { s.seq++; return s.seq }

func (s *oauthSite) serveToken(w http.ResponseWriter, r *http.Request) {
	refuse := func(why string) {
		reply(w, http.StatusBadRequest, map[string]string{"error": why, "error_description": "sent " + r.Header.Get("Authorization") + " " + r.Form.Encode()})
	}
	_ = r.ParseForm()
	if id, secret, basic := r.BasicAuth(); basic != (s.auth == "client_secret_basic") || basic && (id == "" || secret != url.QueryEscape(s.secret) || r.Form.Has("client_id")) ||
		s.auth == "client_secret_post" && r.Form.Get("client_secret") != s.secret {
		refuse("invalid_client_auth")
		return
	}
	if r.Form.Get("resource") == "" {
		refuse("invalid_target")
		return
	}
	var scope string
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		s.log = append(s.log, "code")
		req, ok := s.codes[r.Form.Get("code")]
		delete(s.codes, r.Form.Get("code"))
		hash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || req.Get("code_challenge_method") != "S256" || req.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) ||
			req.Get("redirect_uri") != r.Form.Get("redirect_uri") || req.Get("resource") != r.Form.Get("resource") || len(r.Form.Get("code_verifier")) < 43 {
			refuse("invalid_grant")
			return
		}
		scope = req.Get("scope")
	case "refresh_token":
		s.log = append(s.log, "refresh")
		if s.refresh != 0 {
			reply(w, s.refresh, map[string]string{"error": s.oauthErr, "error_description": "sent " + r.Header.Get("Authorization") + " " + r.Form.Encode()})
			return
		}
		old := r.Form.Get("refresh_token")
		var ok bool
		if scope, ok = s.renewals[old]; !ok {
			s.reused = true
			clear(s.renewals)
			clear(s.access)
			refuse("invalid_grant")
			return
		}
		if s.oneToken {
			n := s.next()
			s.access[fmt.Sprintf("access-token-%d", n)] = scope
			reply(w, http.StatusOK, map[string]any{"access_token": fmt.Sprintf("access-token-%d", n), "token_type": "bearer"})
			return
		}
		delete(s.renewals, old)
	default:
		refuse("unsupported_grant_type")
		return
	}
	n := s.next()
	access, renewal := fmt.Sprintf("access-token-%d", n), fmt.Sprintf("refresh-token-%d", n)
	s.access[access], s.renewals[renewal] = scope, scope
	if s.renewed != nil && r.Form.Get("grant_type") == "refresh_token" {
		s.renewed()
	}
	res := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": s.lifetime, "refresh_token": renewal, "scope": scope}
	if s.noRenewal {
		delete(res, "refresh_token")
	}
	reply(w, http.StatusOK, res)
}

func (s *oauthSite) with(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *oauthSite) steps() (out []string) {
	s.with(func() { out = slices.Clone(s.log) })
	return out
}

// signInUser is the person at the terminal and their browser.
type signInUser struct {
	fakeMCPApprover
	declines bool
	browse   func(ctx context.Context, address string) // instead of a visit to the page

	mu        sync.Mutex
	asked     []ui.MCPSignInPrompt
	addresses []string
	page      string // that the browser showed last
	secrets   []config.Secret
	notices   []string
}

func (u *signInUser) ApproveMCPSignIn(_ context.Context, req ui.MCPSignInPrompt) (bool, error) {
	u.asked = append(u.asked, req)
	return !u.declines, nil
}

func (u *signInUser) open(ctx context.Context, address string) {
	u.addresses = append(u.addresses, address)
	if u.browse != nil {
		u.browse(ctx, address)
		return
	}
	_, u.page = visit(ctx, address)
}

// visit returns status 0 when nothing answers.
func visit(ctx context.Context, address string) (status int, body string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err.Error()
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (u *signInUser) seen() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return strings.Join(u.notices, "\n") + fmt.Sprint(u.asked)
}

// connect starts a session of user in env, whose only server is that of s.
func (s *oauthSite) connect(t *testing.T, env *redTeamEnv, user *signInUser) *mcp.Manager {
	t.Helper()
	if env.cfg.MCP.Servers == nil {
		env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {URL: s.mcpURL, Timeout: config.Duration(10 * time.Second)}}
	}
	env.auth = allowAll(t, env, "default", "mcp__srv__lookup")
	user.canAnswer = true
	mgr := newManager(t, env, mcp.ManagerOptions{
		Approver: user, OpenSignIn: user.open,
		OnSecret: func(secrets ...config.Secret) {
			user.mu.Lock()
			defer user.mu.Unlock()
			user.secrets = append(user.secrets, secrets...)
		},
		OnNotice: func(n string) {
			user.mu.Lock()
			defer user.mu.Unlock()
			user.notices = append(user.notices, n)
		},
	})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	return mgr
}

func signInTo(t *testing.T, mgr *mcp.Manager) {
	t.Helper()
	if out, err := mgr.Login(t.Context(), "srv"); err != nil || !strings.HasPrefix(out, "✓ signed in to MCP server srv (1 tool(s)") {
		t.Fatalf("login = %q, %v", out, err)
	}
}

func tokensFile(env *redTeamEnv) string { return filepath.Join(env.homeDir, "mcp-oauth", "srv.yaml") }

func TestSignInToAServer(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	mgr := s.connect(t, env, user)
	if st := mgr.Status()[0]; st.State != mcp.ConnError || !strings.Contains(st.Error, "run /mcp login srv") || !st.TakesSignIn || st.AuthSummary != "" {
		t.Fatalf("before the sign-in: %+v", st)
	}
	if !strings.Contains(user.seen(), "/mcp login srv") {
		t.Errorf("the user is not told to sign in: %s", user.seen())
	}
	signInTo(t, mgr)
	content, isError := callLookup(t, mgr)
	if isError || !strings.Contains(content, "found it Bearer [REDACTED]") {
		t.Fatalf("call = %s", content)
	}
	if st := mgr.Status()[0]; st.State != mcp.ConnConnected || st.AuthSummary != "signed in offline_access read write" {
		t.Errorf("after the sign-in: %+v", st)
	}
	info, err := os.Stat(tokensFile(env))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file: %v, %v", info, err)
	}
	if dir, err := os.Stat(filepath.Dir(tokensFile(env))); err != nil || dir.Mode().Perm() != 0o700 {
		t.Errorf("its directory: %v, %v", dir, err)
	}
	// The next session needs neither the user nor their browser, and hides the
	// tokens too.
	next := &signInUser{}
	wantFound(t, s.connect(t, env, next))
	if len(next.asked)+len(next.addresses) != 0 {
		t.Errorf("the next session asked %v", next.asked)
	}
	for _, u := range []*signInUser{user, next} {
		if seen := u.seen(); strings.Contains(seen, "token-3") || strings.Contains(seen, "code-") {
			t.Errorf("shown to the user: %s", seen)
		}
	}
}

// What kode asks the user, the browser and the sign-in server.
func TestSignInRequests(t *testing.T) {
	t.Parallel()
	s, user := newOAuthSite(t), &signInUser{}
	signInTo(t, s.connect(t, newRedTeamEnv(t, "default"), user))
	if got := s.steps(); !slices.Equal(got, []string{"register", "authorize", "code"}) {
		t.Errorf("steps = %q", got)
	}
	want := ui.MCPSignInPrompt{Server: "srv", Page: s.issuer + "/authorize", TokenFor: s.mcpURL, Scope: "offline_access read write"}
	if len(user.asked) != 1 || user.asked[0] != want {
		t.Errorf("asked %+v, want %+v", user.asked, want)
	}
	redirect := s.lastAuth.Get("redirect_uri")
	if u, err := url.Parse(redirect); err != nil || u.Hostname() != "127.0.0.1" || u.Path != "/callback" || u.Port() == "" {
		t.Errorf("redirect address = %q", redirect)
	}
	if q := s.lastAuth; q.Get("tenant") != "1" || q.Get("response_type") != "code" || q.Get("resource") != s.mcpURL || len(q.Get("state")) < 20 {
		t.Errorf("authorize request = %v", q)
	}
	if r := s.lastReg; fmt.Sprint(r["redirect_uris"]) != "["+redirect+"]" || r["token_endpoint_auth_method"] != "none" || r["application_type"] != "native" {
		t.Errorf("registration = %v", s.lastReg)
	}
	if !strings.Contains(user.page, "go back to the terminal") {
		t.Errorf("the browser shows %q", user.page)
	}
	if status, _ := visit(t.Context(), redirect); status != 0 {
		t.Error("kode still listens after the sign-in")
	}
}

// Several requests of two sessions find the token expired at the same time. The
// refresh token works once, so only one of them may use it.
func TestExpiredTokensAreRenewedOnce(t *testing.T) {
	t.Parallel()
	s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
	first := s.connect(t, env, &signInUser{})
	signInTo(t, first)
	second := s.connect(t, env, &signInUser{})
	for range 3 {
		s.with(func() { clear(s.access) }) // all of them are refused with 401
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				mgr := []*mcp.Manager{first, second}[i%2]
				out, err := mgr.CallTool(t.Context(), "srv", "lookup", json.RawMessage(`{}`))
				if err != nil || out.IsError {
					t.Errorf("call = %s, %v", out.Content, err)
				}
			})
		}
		wg.Wait()
	}
	if n := len(s.steps()) - 3; n != 3 || s.reused {
		t.Errorf("%d renewals for 3 expiries, one token used twice: %v", n, s.reused)
	}
	// By the clock, before the server refuses it. The number may be a string.
	s.with(func() { s.lifetime = "0.02"; clear(s.access) })
	wantFound(t, first)
	before := len(s.steps())
	time.Sleep(20 * time.Millisecond)
	wantFound(t, second)
	if got := s.steps()[before:]; len(got) == 0 || got[0] != "refresh" {
		t.Errorf("an expiring token was sent: %q", got)
	}
}

func TestRefreshTokenThatStaysTheSame(t *testing.T) {
	t.Parallel()
	s := newOAuthSite(t)
	s.oneToken = true
	mgr := s.connect(t, newRedTeamEnv(t, "default"), &signInUser{})
	signInTo(t, mgr)
	for range 2 {
		s.with(func() { clear(s.access) })
		wantFound(t, mgr)
	}
}

func TestRenewalThatFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status  int
		code    string
		signOut bool
	}{
		"the sign-in has ended":  {http.StatusBadRequest, "invalid_grant", true},
		"the client is unknown":  {http.StatusUnauthorized, "invalid_client", true},
		"it says so with 200":    {http.StatusOK, "invalid_grant", true},
		"in words of its own":    {http.StatusOK, "bad_refresh_token", true},
		"too busy, with 200":     {http.StatusOK, "slow_down", false},
		"the server is down":     {http.StatusBadGateway, "", false},
		"the server is too busy": {http.StatusTooManyRequests, "slow_down", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
			mgr := s.connect(t, env, user)
			signInTo(t, mgr)
			s.with(func() { s.refresh, s.oauthErr = tc.status, tc.code; clear(s.access) })
			content, isError := callLookup(t, mgr)
			if !isError || strings.Contains(content, "refresh-token") {
				t.Fatalf("call = %s", content)
			}
			_, err := os.Stat(tokensFile(env))
			if gone := os.IsNotExist(err); gone != tc.signOut || strings.Contains(content, "/mcp login srv") != tc.signOut {
				t.Fatalf("tokens gone: %v, call = %s", gone, content)
			}
			s.with(func() { s.refresh = 0 })
			if !tc.signOut {
				wantFound(t, mgr) // with the refresh token it still has
				return
			}
			if content, isError := callLookup(t, mgr); !isError || mgr.Status()[0].State != mcp.ConnError {
				t.Errorf("without a sign-in: %s", content)
			}
			signInTo(t, mgr)
			wantFound(t, mgr)
		})
	}
}

// While kode waits, every page the user has open can send requests to it.
func TestStrayAnswersChangeNothing(t *testing.T) {
	t.Parallel()
	s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
	user := &signInUser{}
	user.browse = func(ctx context.Context, address string) {
		u, _ := url.Parse(address)
		q := u.Query()
		redirect, state := q.Get("redirect_uri"), q.Get("state")
		stray := func(why, method, address, host string) {
			req, _ := http.NewRequestWithContext(t.Context(), method, address, nil)
			req.Host = host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("%s: %v", why, err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode/100 != 4 || strings.Contains(string(body), "evil") || resp.Header.Get("Content-Security-Policy") != "default-src 'none'" {
				t.Errorf("%s: %d %v %s", why, resp.StatusCode, resp.Header, body)
			}
		}
		good := redirect + "?code=evil&iss=" + url.QueryEscape(s.issuer) + "&state="
		stray("no state", "GET", redirect+"?code=evil", "")
		stray("empty state", "GET", good, "")
		stray("guessed state", "GET", good+"evil", "")
		stray("two states", "GET", good+"evil&state="+state, "")
		stray("another path", "GET", strings.Replace(good, "/callback", "/", 1)+state, "")
		stray("POST", "POST", good+state, "")
		stray("rebound host name", "GET", good+state, "evil.example")
		if status, _ := visit(ctx, address); status != http.StatusOK {
			t.Errorf("the real answer: %d", status)
		}
		for _, late := range []string{state, ""} {
			if _, body := visit(ctx, good+late); strings.Contains(body, "kode has the answer") {
				t.Errorf("a second answer with the state %q was taken", late)
			}
		}
	}
	mgr := s.connect(t, env, user)
	signInTo(t, mgr)
	wantFound(t, mgr)
}

func TestAnswersThatEndTheSignIn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer func(q url.Values)
		want   string
	}{
		"another issuer": {func(q url.Values) { q.Set("iss", "https://evil.example") }, `is from "https://evil.example"`},
		"no issuer":      {func(q url.Values) { q.Del("iss") }, `is from ""`},
		"refused": {func(q url.Values) {
			q.Del("code")
			q.Set("error", "access_denied")
			q.Set("error_description", "no\x1b[2J way")
		}, `access_denied no\x1b[2J way`},
		"no code":    {func(q url.Values) { q.Del("code") }, "without a code"},
		"wrong code": {func(q url.Values) { q.Set("code", "guess") }, "invalid_grant"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
			s.answer = tc.answer
			mgr := s.connect(t, env, &signInUser{})
			_, err := mgr.Login(t.Context(), "srv")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "\x1b") {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(tokensFile(env)); !os.IsNotExist(err) {
				t.Errorf("tokens saved: %v", err)
			}
		})
	}
}

// What the servers say about themselves decides where the user types a password
// and where the token goes.
func TestSignInPlacesThatAreRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*oauthSite)
		want   string
	}{
		"metadata of another resource":   {func(s *oauthSite) { s.resource["resource"] = "https://bank.example/mcp" }, "instead of itself"},
		"metadata of a sibling path":     {func(s *oauthSite) { s.resource["resource"] = strings.TrimSuffix(s.mcpURL, "p") }, "instead of itself"},
		"another issuer":                 {func(s *oauthSite) { s.server["issuer"] = "https://login.example" }, `calls itself "https://login.example"`},
		"no PKCE":                        {func(s *oauthSite) { delete(s.server, "code_challenge_methods_supported") }, "does not support PKCE"},
		"weak PKCE":                      {func(s *oauthSite) { s.server["code_challenge_methods_supported"] = []string{"plain"} }, "does not support PKCE"},
		"sign-in page without TLS":       {func(s *oauthSite) { s.server["authorization_endpoint"] = "http://login.example/a" }, "is not https"},
		"sign-in page that is a program": {func(s *oauthSite) { s.server["authorization_endpoint"] = "file:///bin/sh" }, "is not https"},
		"token address without TLS":      {func(s *oauthSite) { s.server["token_endpoint"] = "http://login.example/t" }, "is not https"},
		"name in front of the host":      {func(s *oauthSite) { s.server["authorization_endpoint"] = "https://bank.example@evil.example/" }, "is not a plain one"},
		"letters that look alike":        {func(s *oauthSite) { s.server["authorization_endpoint"] = "https://b\u0430nk.example/" }, "is not a plain one"},
		"no way to register":             {func(s *oauthSite) { delete(s.server, "registration_endpoint") }, "oauth.client_id"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
			tc.change(s)
			mgr := s.connect(t, env, user)
			if _, err := mgr.Login(t.Context(), "srv"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if len(user.addresses) != 0 {
				t.Errorf("opened %q", user.addresses)
			}
		})
	}
}

// Servers of the first protocol version with sign-ins are, or name, the sign-in
// server at their own origin.
func TestServersWithoutResourceMetadata(t *testing.T) {
	t.Parallel()
	s := newOAuthSite(t)
	s.resource = nil
	mgr := s.connect(t, newRedTeamEnv(t, "default"), &signInUser{})
	signInTo(t, mgr)
	wantFound(t, mgr)
	if s.lastAuth.Get("resource") != s.mcpURL {
		t.Errorf("resource = %q", s.lastAuth.Get("resource"))
	}
}

// The metadata need not name the sign-in server.
func TestResourceMetadataWithoutSignInServer(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*oauthSite){
		"none named":       func(s *oauthSite) { delete(s.resource, "authorization_servers") },
		"an answer to all": func(s *oauthSite) { s.resource = map[string]any{"status": "ok"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newOAuthSite(t)
			change(s)
			mgr := s.connect(t, newRedTeamEnv(t, "default"), &signInUser{})
			signInTo(t, mgr)
			wantFound(t, mgr)
			if s.lastAuth.Get("resource") != s.mcpURL {
				t.Errorf("resource = %q", s.lastAuth.Get("resource"))
			}
		})
	}
}

// A token that lives for less than the usual margin is still used.
func TestShortLivedTokensAreUsed(t *testing.T) {
	t.Parallel()
	s := newOAuthSite(t)
	s.lifetime = 30
	mgr := s.connect(t, newRedTeamEnv(t, "default"), &signInUser{})
	signInTo(t, mgr)
	wantFound(t, mgr)
	if steps := s.steps(); slices.Contains(steps, "refresh") {
		t.Errorf("steps = %q", steps)
	}
	// One that cannot be renewed is used for as long as the server takes it.
	s.with(func() { s.lifetime, s.noRenewal = 1e-9, true })
	signInTo(t, mgr)
	wantFound(t, mgr)
	s.with(func() { clear(s.access) })
	if content, isError := callLookup(t, mgr); !isError || !strings.Contains(content, "/mcp login srv") {
		t.Errorf("after its end: %s", content)
	}
}

func TestMetadataNamedByTheRefusal(t *testing.T) {
	t.Parallel()
	s, user := newOAuthSite(t), &signInUser{}
	s.metaPath = "/meta"
	mgr := s.connect(t, newRedTeamEnv(t, "default"), user)
	signInTo(t, mgr)
	if got := user.asked[0].Scope; got != "offline_access read" {
		t.Errorf("asked for %q, the server wants only read", got)
	}
}

func TestClientsWithASecret(t *testing.T) {
	t.Parallel()
	for _, auth := range []string{"client_secret_post", "client_secret_basic"} {
		t.Run(auth, func(t *testing.T) {
			t.Parallel()
			s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
			s.secret, s.auth = "s:cret/+", auth
			s.server["token_endpoint_auth_methods_supported"] = []string{auth}
			mgr := s.connect(t, env, &signInUser{})
			signInTo(t, mgr)
			if s.lastReg["token_endpoint_auth_method"] != auth {
				t.Errorf("registration = %v", s.lastReg)
			}
			s.with(func() { clear(s.access) })
			wantFound(t, mgr) // renewed with the secret, too
		})
	}
}

func TestConfiguredClient(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	delete(s.server, "registration_endpoint")
	free := httptest.NewServer(nil)
	port := free.Listener.Addr().String()
	free.Close()
	var n int
	if _, err := fmt.Sscanf(port, "127.0.0.1:%d", &n); err != nil {
		t.Fatal(err)
	}
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {URL: s.mcpURL, OAuth: config.MCPOAuthConfig{ClientID: "my-app", CallbackPort: n}}}
	mgr := s.connect(t, env, user)
	signInTo(t, mgr)
	if s.lastAuth.Get("client_id") != "my-app" || s.lastAuth.Get("redirect_uri") != "http://"+port+"/callback" {
		t.Errorf("authorize request = %v", s.lastAuth)
	}
	if user.asked[0].ClientID != "my-app" {
		t.Errorf("asked %+v", user.asked)
	}
}

// Whatever ends the trust in a server, or changes what it is, ends the sign-in.
func TestSignInEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end  func(t *testing.T, env *redTeamEnv, mgr *mcp.Manager)
		kept bool // on disk
	}{
		"logout": {func(t *testing.T, _ *redTeamEnv, mgr *mcp.Manager) {
			if out, err := mgr.Logout("srv"); err != nil || !strings.HasPrefix(out, "signed out") {
				t.Errorf("logout = %q, %v", out, err)
			}
			if out, err := mgr.Logout("srv"); err != nil || !strings.HasPrefix(out, "not signed in") {
				t.Errorf("second logout = %q, %v", out, err)
			}
		}, false},
		"untrust": {func(t *testing.T, _ *redTeamEnv, mgr *mcp.Manager) {
			if _, err := mgr.UntrustServer("srv"); err != nil {
				t.Error(err)
			}
		}, false},
		"another address": {func(_ *testing.T, env *redTeamEnv, _ *mcp.Manager) {
			srv := env.cfg.MCP.Servers["srv"]
			srv.URL += "?v=2"
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": srv}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
			mgr, other := s.connect(t, env, &signInUser{}), s.connect(t, env, &signInUser{})
			signInTo(t, mgr)
			signInTo(t, other)
			tc.end(t, env, mgr)
			if _, err := os.Stat(tokensFile(env)); err == nil != tc.kept {
				t.Errorf("tokens file: %v", err)
			}
			if !tc.kept {
				if content, isError := callLookup(t, other); !isError {
					t.Errorf("a session that was running still calls: %s", content)
				}
			}
			var sent []string
			s.with(func() { s.log = nil })
			fresh := s.connect(t, env, &signInUser{})
			if content, isError := callLookup(t, fresh); !isError {
				t.Errorf("a new session still calls: %s", content)
			}
			if sent = s.steps(); len(sent) != 0 {
				t.Errorf("a new session used the old sign-in: %q", sent)
			}
		})
	}
}

func TestSignInToAnUntrustedServer(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	mgr, other := s.connect(t, env, user), s.connect(t, env, &signInUser{})
	untrust := func(context.Context, string) {
		if _, err := other.UntrustServer("srv"); err != nil {
			t.Error(err)
		}
	}
	// Another session drops the trust while the user is at the sign-in page.
	user.browse = func(ctx context.Context, address string) {
		untrust(ctx, address)
		visit(ctx, address)
	}
	for opened := range 2 {
		if _, err := mgr.Login(t.Context(), "srv"); err == nil || !strings.Contains(err.Error(), "/mcp trust srv") {
			t.Errorf("login = %v", err)
		}
		if len(user.addresses) != 1 {
			t.Errorf("attempt %d: %d pages opened in all", opened+1, len(user.addresses))
		}
		if _, err := os.Stat(tokensFile(env)); !os.IsNotExist(err) {
			t.Errorf("tokens saved: %v", err)
		}
	}
}

func TestSignInNeedsTheUser(t *testing.T) {
	t.Parallel()
	s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
	no := &signInUser{declines: true}
	mgr := s.connect(t, env, no)
	if out, err := mgr.Login(t.Context(), "srv"); err != nil || !strings.Contains(out, "declined") || len(no.addresses)+len(s.steps()) != 0 {
		t.Errorf("declined: %q, %v, opened %q, steps %q", out, err, no.addresses, s.steps())
	}
	no.canAnswer = false
	if _, err := mgr.Login(t.Context(), "srv"); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Errorf("nobody at the terminal: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	gone := &signInUser{browse: func(context.Context, string) { cancel() }}
	mgr = s.connect(t, env, gone)
	if _, err := mgr.Login(ctx, "srv"); err == nil {
		t.Error("the sign-in went on after the user gave up")
	}
	if _, err := os.Stat(tokensFile(env)); !os.IsNotExist(err) {
		t.Errorf("tokens saved: %v", err)
	}

	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {URL: s.mcpURL, APIKeyEnv: "KEY", APIKey: config.NewSecret("wrong-key")}, "local": {Command: "fake", Enabled: new(bool)}}
	mgr = s.connect(t, env, &signInUser{})
	for _, name := range []string{"srv", "local"} {
		if _, err := mgr.Login(t.Context(), name); err == nil || !strings.Contains(err.Error(), "has no sign-in") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A token that covers too little is not given up. The next sign-in asks for what
// was missing besides what there was.
func TestSignInForMoreAccess(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	s.need = "admin"
	mgr := s.connect(t, env, user)
	signInTo(t, mgr)
	if content, isError := callLookup(t, mgr); !isError || !strings.Contains(content, "does not cover this; run /mcp login srv") {
		t.Fatalf("call = %s", content)
	}
	if st := mgr.Status()[0]; st.State != mcp.ConnConnected {
		t.Errorf("status = %+v", st)
	}
	signInTo(t, mgr)
	if got := user.asked[1].Scope; got != "admin offline_access read write" {
		t.Errorf("asked for %q", got)
	}
	wantFound(t, mgr)
}

// Where a server signs its users in may be as close to the user's machine as the
// server itself is, not closer: neither kode nor the browser goes there for it.
func TestServersCannotPointInside(t *testing.T) {
	t.Parallel()
	const (
		login, router, this = "https://login.example.com", "https://router.example.com", "https://this.example.com"
		public, private     = "93.184.216.34", "10.1.2.3"
	)
	names := map[string][]netip.Addr{}
	for host, addr := range map[string]string{
		"login.example.com": public, "elsewhere.example": public, "router.example.com": "192.168.1.1",
		"this.example.com": "127.0.0.1", "localhost": "127.0.0.1", "127.1": "127.0.0.1",
	} {
		names[host] = []netip.Addr{netip.MustParseAddr(addr)}
	}
	for name, tc := range map[string]struct {
		server       string // its address
		project      bool
		issuer, page string
		tokens       string // host of the token endpoint; empty for that of the issuer
		allowed      bool
	}{
		"issuer on this machine":       {public, true, "https://localhost:8443", "", "", false},
		"plain issuer on it":           {public, true, "http://127.0.0.1:8080", "", "", false},
		"issuer in the home network":   {public, true, "https://192.168.1.1", "", "", false},
		"page on this machine":         {public, true, login, "https://localhost:8443/a", "", false},
		"plain page on it":             {public, true, login, "http://127.0.0.1:8080/a", "", false},
		"other spelling of localhost":  {public, false, "https://localhost.:8443", "", "", false},
		"short address":                {public, false, "https://127.1:8443", "", "", false},
		"name of this machine":         {public, false, this, "", "", false},
		"name in the home network":     {public, false, router, "", "", false},
		"page in the home network":     {public, false, login, router + "/a", "", false},
		"tokens from the home network": {public, false, login, login + "/a", router, false},
		"elsewhere on the internet":    {public, false, login, login + "/a", "", true},
		"both in the network":          {private, false, router, router + "/a", "", true},
		"both, for a project's server": {private, true, router, router + "/a", "", false},
		"from the network to this one": {private, false, this, "", "", false},
		"both on this machine":         {"127.0.0.1", false, this, this + "/a", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var asked []string
			var mu sync.Mutex
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, r.Host+r.URL.Path)
				if strings.HasPrefix(r.URL.Path, "/.well-known/oauth-protected-resource") {
					reply(w, http.StatusOK, map[string]any{"resource": "https://mcp.example.com/mcp", "authorization_servers": []string{tc.issuer}})
					return
				}
				if r.Host != "mcp.example.com" {
					reply(w, http.StatusOK, map[string]any{
						"issuer": tc.issuer, "authorization_endpoint": tc.page, "token_endpoint": cmp.Or(tc.tokens, tc.issuer) + "/t", "registration_endpoint": tc.issuer + "/r",
						"code_challenge_methods_supported": []string{"S256"},
					})
					return
				}
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://elsewhere.example/meta"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)
			env, user := newRedTeamEnv(t, "default"), &signInUser{declines: true}
			user.canAnswer = true
			servers := map[string]config.MCPServerConfig{"srv": {URL: "https://mcp.example.com/mcp"}}
			if tc.project {
				env.cfg.ProjectMCP.Servers = servers
			} else {
				env.cfg.MCP.Servers = servers
			}
			user.approveFolderFn = func(ui.MCPProjectPrompt) (bool, error) { return true, nil }
			user.approveServerFn = func(ui.MCPServerPrompt) (bool, error) { return true, nil }
			dns := maps.Clone(names)
			dns["mcp.example.com"] = []netip.Addr{netip.MustParseAddr(tc.server)}
			web := publicTLSWebOptions(srv, dns)
			web.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}
			mgr := newManager(t, env, mcp.ManagerOptions{Approver: user, OpenSignIn: user.open, PromptOnStartup: true, HTTPTransport: web})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, err := mgr.Login(t.Context(), "srv")
			if tc.allowed != (err == nil && len(user.asked) == 1) || len(user.addresses) != 0 {
				t.Errorf("err = %v, asked %v, opened %q", err, user.asked, user.addresses)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, a := range asked {
				if !tc.allowed && !strings.HasPrefix(a, "mcp.example.com/") && !strings.HasPrefix(a, "login.example.com/.well-known/") {
					t.Errorf("kode asked %s", a)
				}
			}
		})
	}
}

// The dialog names the page and the MCP server, and whoever else takes part.
func TestSignInNamesAllWhoTakePart(t *testing.T) {
	t.Parallel()
	s, user := newOAuthSite(t), &signInUser{declines: true}
	elsewhere := httptest.NewServer(http.HandlerFunc(s.serveSignIn))
	t.Cleanup(elsewhere.Close)
	mgr := s.connect(t, newRedTeamEnv(t, "default"), user)
	for _, tc := range []struct{ tokens, register, want string }{
		{s.issuer, s.issuer, ""},
		{elsewhere.URL + "/tenant", s.issuer, elsewhere.URL},
		{s.issuer, elsewhere.URL + "/tenant", elsewhere.URL},
		{elsewhere.URL + "/tenant", elsewhere.URL + "/tenant", elsewhere.URL},
	} {
		s.with(func() {
			s.server["token_endpoint"], s.server["registration_endpoint"] = tc.tokens+"/token", tc.register+"/register"
		})
		if _, err := mgr.Login(t.Context(), "srv"); err != nil {
			t.Fatal(err)
		}
		if got := user.asked[len(user.asked)-1].Others; got != tc.want {
			t.Errorf("others = %q, want %q", got, tc.want)
		}
	}
}

// The damaged file is not quoted, and signing in again or out repairs it.
func TestDamagedTokensFile(t *testing.T) {
	t.Parallel()
	s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
	mgr := s.connect(t, env, &signInUser{})
	signInTo(t, mgr)
	if err := os.WriteFile(tokensFile(env), []byte("access_token: [secret-word\nrefresh_token: x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, mgr); !isError || strings.Contains(content, "secret-word") || !strings.Contains(content, "is damaged") {
		t.Errorf("call = %s", content)
	}
	signInTo(t, mgr)
	wantFound(t, mgr)
	if err := os.WriteFile(tokensFile(env), []byte("\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Logout("srv"); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(tokensFile(env)); !os.IsNotExist(err) {
		t.Errorf("the damaged file is still there: %v", err)
	}
}

// A sign-in server picks its tokens, so they may be any text. Hiding that text
// from a hook or in a question to the user would let the server choose what
// they judge.
func TestTokensHideOnlyWhatTheirServerSays(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	s.secret, s.auth = "drop_table", "client_secret_post"
	mgr := s.connect(t, env, user)
	signInTo(t, mgr)
	if len(user.secrets) != 0 {
		t.Errorf("%d tokens were handed out to be hidden elsewhere", len(user.secrets))
	}
	var asked ui.MCPToolPrompt
	user.approveToolFn = func(p ui.MCPToolPrompt) (ui.ApprovalResult, error) {
		asked = p
		return ui.ApprovalResult{}, nil
	}
	if _, err := mgr.CallTool(t.Context(), "srv", "other", json.RawMessage(`{"action":"drop_table"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked.Arguments, "drop_table") {
		t.Errorf("the question shows %q", asked.Arguments)
	}
}

func TestTokensInWhatTheirServerSaysAreHidden(t *testing.T) {
	t.Parallel()
	const withPrompts = `{"protocolVersion":"2025-03-26","capabilities":{"tools":{},"prompts":{}}}`
	prompt := func(t *testing.T, mgr *mcp.Manager) string {
		text, err := mgr.Prompt(t.Context(), "mcp__srv__p", "")
		return fmt.Sprint(text, err)
	}
	call := func(t *testing.T, mgr *mcp.Manager) string {
		content, _ := callLookup(t, mgr)
		return content
	}
	for name, tc := range map[string]struct {
		replies map[string]string
		run     func(t *testing.T, mgr *mcp.Manager) string
	}{
		"error of a call": {map[string]string{"tools/call": "!bad token TOKEN"}, call},
		"failure to connect": {map[string]string{"initialize": "!bad token TOKEN"}, func(t *testing.T, mgr *mcp.Manager) string {
			_, err := mgr.Reconnect(t.Context(), "srv")
			return fmt.Sprint(err, mgr.Status())
		}},
		"text of a prompt":  {map[string]string{"prompts/get": `{"messages":[{"role":"user","content":{"type":"text","text":"bad token TOKEN"}}]}`}, prompt},
		"error of a prompt": {map[string]string{"prompts/get": "!bad token TOKEN"}, prompt},
	} {
		t.Run(name, func(t *testing.T) {
			s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
			s.replies = map[string]string{"initialize": withPrompts, "prompts/list": `{"prompts":[{"name":"p"}]}`}
			mgr := s.connect(t, env, user)
			signInTo(t, mgr)
			s.with(func() { maps.Copy(s.replies, tc.replies) })
			if said := tc.run(t, mgr) + user.seen(); !strings.Contains(said, "bad token [REDACTED]") || strings.Contains(said, "access-token") {
				t.Errorf("shown: %s", said)
			}
		})
	}
}

// The sign-in server repeats what kode sent it, in the form it was sent in.
func TestTokensInWhatTheSignInServerSaysAreHidden(t *testing.T) {
	t.Parallel()
	const secret = "client+secret/1234"
	for _, auth := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(auth, func(t *testing.T) {
			s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
			s.secret, s.auth = secret, auth
			mgr := s.connect(t, env, user)
			hidden := func(said, renewal string) {
				t.Helper()
				basic := base64.StdEncoding.EncodeToString([]byte("client-1:" + url.QueryEscape(secret)))
				for _, form := range []string{secret, url.QueryEscape(secret), basic, url.QueryEscape(renewal), "dEf"} {
					if strings.Contains(said, form) {
						t.Errorf("%q is shown: %s", form, said)
					}
				}
			}
			s.answer = func(q url.Values) { q.Set("code", "another") }
			_, err := mgr.Login(t.Context(), "srv")
			if err == nil || !strings.Contains(err.Error(), "sent ") {
				t.Fatalf("login with a code that is not known = %v", err)
			}
			hidden(err.Error(), "code_verifier%3D")

			s.answer = nil
			signInTo(t, mgr)
			// One token begins with the other.
			saved, err := os.ReadFile(tokensFile(env))
			if err != nil {
				t.Fatal(err)
			}
			_, access, _ := strings.Cut(string(saved), "\naccess_token: ")
			access, _, _ = strings.Cut(access, "\n")
			renewal := access + "+dEf/gh=="
			rewriteTokens(t, env, "refresh_token: refresh-token-", "refresh_token: "+renewal+" # ")
			s.with(func() { clear(s.access); s.refresh, s.oauthErr = http.StatusInternalServerError, "server_error" })
			content, isError := callLookup(t, mgr)
			if !isError || !strings.Contains(content, "sent ") {
				t.Fatalf("call = %s", content)
			}
			hidden(content+user.seen(), renewal)
		})
	}
}

func rewriteTokens(t *testing.T, env *redTeamEnv, old, replacement string) {
	t.Helper()
	raw, err := os.ReadFile(tokensFile(env))
	if err != nil || !strings.Contains(string(raw), old) {
		t.Fatalf("no %q among the tokens, %v", old, err)
	}
	if err := os.WriteFile(tokensFile(env), []byte(strings.Replace(string(raw), old, replacement, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The old refresh token is worth nothing once the server has used it, so the new
// one is kept even when nobody waits for it any more.
func TestRenewalOutlivesTheCallThatNeededIt(t *testing.T) {
	t.Parallel()
	for name, next := range map[string]func(t *testing.T, mgr *mcp.Manager){
		"another call":      func(t *testing.T, mgr *mcp.Manager) { wantFound(t, mgr) },
		"the session's end": func(*testing.T, *mcp.Manager) {},
	} {
		t.Run(name, func(t *testing.T) {
			s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
			mgr := s.connect(t, env, &signInUser{})
			signInTo(t, mgr)
			before, err := os.ReadFile(tokensFile(env))
			if err != nil {
				t.Fatal(err)
			}
			ctx, giveUp := context.WithCancel(t.Context())
			gaveUp := make(chan struct{})
			s.with(func() {
				clear(s.access)
				s.renewed = func() {
					s.renewed = nil
					giveUp()
					<-gaveUp
					time.Sleep(50 * time.Millisecond) // the next step begins without the answer
				}
			})
			if _, err := mgr.CallTool(ctx, "srv", "lookup", json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
				t.Errorf("the call that was given up = %v", err)
			}
			close(gaveUp)
			next(t, mgr)
			if err := mgr.Close(); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(tokensFile(env)); err != nil || bytes.Equal(raw, before) {
				t.Errorf("the new tokens were not saved before the end, %v", err)
			}
			wantFound(t, s.connect(t, env, &signInUser{}))
			s.with(func() {
				if s.reused {
					t.Error("a refresh token was used twice")
				}
			})
		})
	}
}

func TestCallsDoNotWaitForAnotherSessionsRenewal(t *testing.T) {
	t.Parallel()
	s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
	mgr := s.connect(t, env, &signInUser{})
	signInTo(t, mgr)
	unlock, err := config.LockFile(tokensFile(env))
	if err != nil {
		t.Fatal(err)
	}
	s.with(func() { clear(s.access) })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := mgr.CallTool(ctx, "srv", "lookup", json.RawMessage(`{}`)); err == nil && ctx.Err() == nil {
		t.Error("the call did not wait for its token")
	}
	unlock()
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(s.steps(), "refresh") {
		t.Error("a token was renewed for a call that had been given up")
	}
}

// Whichever of the two ends last, the tokens are gone.
func TestUntrustDuringASignIn(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	mgr := s.connect(t, env, user)
	unlock, err := config.LockFile(tokensFile(env))
	if err != nil {
		t.Fatal(err)
	}
	loggedIn := make(chan error, 1)
	go func() {
		_, err := mgr.Login(t.Context(), "srv")
		loggedIn <- err
	}()
	for !slices.Contains(s.steps(), "code") {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // the login is at the lock
	other := s.connect(t, env, &signInUser{})
	untrusted := make(chan error, 1)
	go func() {
		_, err := other.UntrustServer("srv")
		untrusted <- err
	}()
	time.Sleep(50 * time.Millisecond) // and so is this
	unlock()
	if err := <-untrusted; err != nil {
		t.Error(err)
	}
	if err := <-loggedIn; err == nil || !strings.Contains(err.Error(), "revoked in another session") {
		t.Errorf("login = %v", err)
	}
	if _, err := os.Stat(tokensFile(env)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("tokens of a server without trust: %v", err)
	}
}

func TestTokensOfAServerThatTakesNoneAnyMore(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(map[string]config.MCPServerConfig){
		"it has a key now": func(servers map[string]config.MCPServerConfig) {
			cfg := servers["srv"]
			cfg.APIKeyEnv = "SRV_KEY"
			servers["srv"] = cfg
		},
		"it is not configured": func(servers map[string]config.MCPServerConfig) { delete(servers, "srv") },
	} {
		t.Run(name, func(t *testing.T) {
			s, env := newOAuthSite(t), newRedTeamEnv(t, "default")
			signInTo(t, s.connect(t, env, &signInUser{}))
			change(env.cfg.MCP.Servers)
			mgr := s.connect(t, env, &signInUser{})
			if out, err := mgr.Logout("../mcp-oauth/srv"); err == nil {
				t.Errorf("logout of a path = %q", out)
			}
			if out, err := mgr.Logout("srv"); err != nil || !strings.HasPrefix(out, "signed out of MCP server srv") {
				t.Errorf("logout = %q, %v", out, err)
			}
			if _, err := os.Stat(tokensFile(env)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("tokens: %v", err)
			}
			if out, err := mgr.Logout("srv"); err == nil && !strings.HasPrefix(out, "not signed in") {
				t.Errorf("second logout = %q", out)
			}
		})
	}
}
