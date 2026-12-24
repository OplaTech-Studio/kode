package signin_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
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
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/signin"
)

// openAI stands in for auth.openai.com. It does what
// developers.openai.com/siwc/token-sharing-open-source says, and refuses all it
// does not say. A code and a refresh token work once.
type openAI struct {
	mu     sync.Mutex
	scope  string                                            // granted
	answer func(url.Values)                                  // changes the answer of the sign-in page
	refuse func(w http.ResponseWriter, form url.Values) bool // of the token endpoint

	seq      int
	asked    []url.Values // of the sign-in page
	codes    map[string]url.Values
	renewals map[string]string // refresh tokens and their client
	revoked  []string
	log      []string
}

const planScope = "openid offline_access resource.invoke chatgpt.tokens.use.direct"

func newOpenAI(t *testing.T) (*openAI, httpclient.WebOptions) {
	t.Helper()
	s := &openAI{scope: planScope, codes: map[string]url.Values{}, renewals: map[string]string{}}
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return s, httpclient.WebOptions{
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		LookupAddr: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "auth.openai.com" {
				return nil, fmt.Errorf("kode looks for %s", host)
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
}

func (s *openAI) next(kind string) string {
	s.seq++
	return fmt.Sprintf("%s-secret-%d", kind, s.seq)
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *openAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = r.ParseForm()
	switch r.Method + " " + r.URL.Path {
	case "GET /.well-known/openid-configuration":
		reply(w, http.StatusOK, map[string]string{"revocation_endpoint": "https://auth.openai.com/revoke"})
	case "POST /revoke":
		if s.renewals[r.PostForm.Get("token")] != r.PostForm.Get("client_id") || r.PostForm.Get("token_type_hint") != "refresh_token" {
			reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": "no such token: " + r.PostForm.Get("token")})
			return
		}
		s.revoked = append(s.revoked, r.PostForm.Get("token"))
	case "POST /api/accounts/oauth/token":
		if s.refuse == nil || !s.refuse(w, r.PostForm) {
			s.token(w, r.PostForm)
		}
	default:
		http.NotFound(w, r)
	}
}

func (s *openAI) token(w http.ResponseWriter, form url.Values) {
	s.log = append(s.log, form.Get("grant_type"))
	var clientID string
	switch form.Get("grant_type") {
	case "authorization_code":
		asked := s.codes[form.Get("code")]
		delete(s.codes, form.Get("code"))
		hash := sha256.Sum256([]byte(form.Get("code_verifier")))
		if asked == nil || asked.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) || asked.Get("redirect_uri") != form.Get("redirect_uri") {
			reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		clientID = asked.Get("issued")
	case "refresh_token":
		clientID = s.renewals[form.Get("refresh_token")]
		delete(s.renewals, form.Get("refresh_token"))
		if clientID == "" {
			reply(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "refresh_token_reused", "message": "used before"}})
			return
		}
	}
	if clientID == "" || form.Get("client_id") != clientID || form.Get("resource") != "https://api.openai.com/v1" || form.Has("client_secret") || form.Has("scope") {
		reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_client", "error_description": form.Encode()})
		return
	}
	refresh := s.next("refresh")
	s.renewals[refresh] = clientID
	reply(w, http.StatusOK, map[string]any{
		"access_token": s.next("access"), "refresh_token": refresh, "id_token": "x.y.z", "token_type": "Bearer", "expires_in": 3600, "scope": s.scope,
	})
}

// browse is the browser of a user who agrees to what the page at address asks.
func (s *openAI) browse(t *testing.T) func(context.Context, string) {
	return func(ctx context.Context, address string) {
		u, err := url.Parse(address)
		if err != nil || u.Scheme+"://"+u.Host+u.Path != "https://auth.openai.com/api/accounts/authorize" {
			t.Errorf("kode opened %s, %v", address, err)
			return
		}
		q := u.Query()
		s.mu.Lock()
		s.asked = append(s.asked, q)
		back := url.Values{"state": {q.Get("state")}, "code": {s.next("code")}, "scope": {s.scope}}
		issued := q.Get("client_id")
		if issued == "dynamic_agent_client" {
			issued = fmt.Sprintf("app-%d", len(s.asked))
			back.Set("client_id", issued)
		}
		q = maps.Clone(q)
		q.Set("issued", issued)
		s.codes[back.Get("code")] = q
		if s.answer != nil {
			s.answer(back)
		}
		s.mu.Unlock()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.Get("redirect_uri")+"?"+back.Encode(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if page, err := io.ReadAll(resp.Body); err != nil || !strings.Contains(string(page), "go back to the terminal") {
			t.Errorf("the browser shows %q, %v", page, err)
		}
	}
}

func TestSignInWithChatGPT(t *testing.T) {
	t.Parallel()
	s, transport := newOpenAI(t)
	home := t.TempDir()
	c := signin.NewChatGPT(home, transport)
	if _, err := c.Token(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "/provider signs you in") || c.SignedIn() {
		t.Errorf("before the sign-in: %v", err)
	}
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	q := s.asked[0]
	for key, want := range map[string]string{
		"client_id": "dynamic_agent_client", "agent_name_hint": "kode", "response_type": "code", "scope": planScope,
		"resource": "https://api.openai.com/v1", "code_challenge_method": "S256",
	} {
		if q.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, q.Get(key), want)
		}
	}
	host := q.Get("ext_agent_host_id")
	if !strings.HasPrefix(host, "urn:uuid:") || q.Get("nonce") == "" || !strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") {
		t.Errorf("asked with %v", q)
	}
	// Another kode on this computer has the sign-in too.
	other := signin.NewChatGPT(home, transport)
	if token, err := other.Token(t.Context(), ""); err != nil || !strings.HasPrefix(token.Value(), "access-secret-") || !other.SignedIn() {
		t.Errorf("the token: %v", err)
	}
	for _, name := range []string{"chatgpt.yaml", "chatgpt-client.yaml"} {
		if info, err := os.Stat(filepath.Join(home, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}

	if err := other.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	if q := s.asked[1]; q.Get("client_id") != "app-1" || q.Has("agent_name_hint") || q.Get("ext_agent_host_id") != host {
		t.Errorf("asked again with %v", q)
	}

	if err := c.SignOut(t.Context()); err != nil || len(s.revoked) != 1 || c.SignedIn() {
		t.Errorf("sign-out: %v, %d revoked", err, len(s.revoked))
	}
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	if q := s.asked[2]; q.Get("client_id") != "dynamic_agent_client" || q.Get("ext_agent_host_id") != host {
		t.Errorf("another account was asked with %v", q)
	}
}

func TestChatGPTSignInThatFailsSavesNoToken(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup func(*openAI)
		want  string
	}{
		"the user says no":     {func(s *openAI) { s.answer = func(q url.Values) { q.Set("error", "access_denied") } }, "access_denied"},
		"the plan is left out": {func(s *openAI) { s.scope = "openid offline_access" }, "does not allow the use of your ChatGPT plan"},
		"no client id":         {func(s *openAI) { s.answer = func(q url.Values) { q.Del("client_id") } }, "without a client id"},
		"no code":              {func(s *openAI) { s.answer = func(q url.Values) { q.Del("code") } }, "without a code"},
		"the server is not there": {func(s *openAI) {
			s.refuse = func(w http.ResponseWriter, _ url.Values) bool { w.WriteHeader(503); return true }
		}, "HTTP 503"},
		"the server repeats what it got": {func(s *openAI) {
			s.refuse = func(w http.ResponseWriter, form url.Values) bool {
				reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": form.Get("code") + " " + form.Get("code_verifier")})
				return true
			}
		}, "[REDACTED] [REDACTED]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, transport := newOpenAI(t)
			tc.setup(s)
			c := signin.NewChatGPT(t.TempDir(), transport)
			err := c.SignIn(t.Context(), s.browse(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") || c.SignedIn() {
				t.Errorf("err = %v, signed in: %v", err, c.SignedIn())
			}
			_ = c.SignIn(t.Context(), s.browse(t))
			if host := s.asked[0].Get("ext_agent_host_id"); s.asked[1].Get("ext_agent_host_id") != host {
				t.Errorf("the next try comes from another computer: %v", s.asked[1])
			}
		})
	}
}

func TestChatGPTSignInForAnotherClientIsRefused(t *testing.T) {
	t.Parallel()
	s, transport := newOpenAI(t)
	c := signin.NewChatGPT(t.TempDir(), transport)
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	before, err := c.Token(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.answer = func(q url.Values) { q.Set("client_id", "app-of-another") }
	if err := c.SignIn(t.Context(), s.browse(t)); err == nil || !strings.Contains(err.Error(), "another client") {
		t.Errorf("err = %v", err)
	}
	if after, err := c.Token(t.Context(), ""); err != nil || after.Value() != before.Value() {
		t.Errorf("the sign-in before it is gone: %v", err)
	}
}

func TestChatGPTTokensAreRenewedOnce(t *testing.T) {
	t.Parallel()
	s, transport := newOpenAI(t)
	home := t.TempDir()
	c := signin.NewChatGPT(home, transport)
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	expire(t, home)
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Go(func() {
			token, err := signin.NewChatGPT(home, transport).Token(t.Context(), "")
			if err != nil {
				t.Error(err)
			}
			tokens[i] = token.Value()
		})
	}
	wg.Wait()
	slices.Sort(tokens)
	if len(slices.Compact(tokens)) != 1 || !slices.Equal(s.log, []string{"authorization_code", "refresh_token"}) {
		t.Errorf("asked for %q", s.log)
	}
}

// expire makes the saved access token one that has to be renewed.
func expire(t *testing.T, home string) {
	t.Helper()
	path := filepath.Join(home, "chatgpt.yaml")
	signIn, err := config.LoadSignIn(path, "")
	if err != nil {
		t.Fatal(err)
	}
	signIn.RenewAt = time.Now()
	if err := config.SaveSignIn(path, signIn); err != nil {
		t.Fatal(err)
	}
}

func TestEndOfTheChatGPTSignIn(t *testing.T) {
	t.Parallel()
	s, transport := newOpenAI(t)
	home := t.TempDir()
	c := signin.NewChatGPT(home, transport)
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	expire(t, home)
	s.refuse = func(w http.ResponseWriter, _ url.Values) bool { w.WriteHeader(http.StatusBadGateway); return true }
	if _, err := c.Token(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "HTTP 502") || !c.SignedIn() {
		t.Errorf("while OpenAI is down: %v, signed in: %v", err, c.SignedIn())
	}
	gaveUp, giveUp := context.WithCancel(t.Context())
	s.refuse = func(http.ResponseWriter, url.Values) bool { giveUp(); return false }
	if token, err := c.Token(gaveUp, ""); err != nil || token.IsEmpty() {
		t.Errorf("Ctrl+C during a renewal loses the new tokens: %v", err)
	}
	expire(t, home)
	s.refuse = nil
	clear(s.renewals)
	if _, err := c.Token(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "/provider signs you in") {
		t.Errorf("after the end: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "chatgpt.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the tokens are still there: %v", err)
	}
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	if q := s.asked[1]; q.Get("client_id") != "app-1" {
		t.Errorf("the same account was asked with %v", q)
	}
	clear(s.renewals)
	if err := c.SignOut(t.Context()); err == nil || !strings.Contains(err.Error(), "signed out on this computer") || strings.Contains(err.Error(), "secret") || c.SignedIn() {
		t.Errorf("sign-out that OpenAI refuses: %v", err)
	}
	if err := c.SignOut(t.Context()); err != nil {
		t.Errorf("sign-out without a sign-in: %v", err)
	}
}

func signedIn(t *testing.T) (*openAI, httpclient.WebOptions, string, *signin.ChatGPT) {
	t.Helper()
	s, transport := newOpenAI(t)
	home := t.TempDir()
	c := signin.NewChatGPT(home, transport)
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil {
		t.Fatal(err)
	}
	return s, transport, home, c
}

// Another session may be renewing, or be suspended while it does.
func TestGivingUpWhileAnotherSessionRenews(t *testing.T) {
	t.Parallel()
	_, _, home, c := signedIn(t)
	expire(t, home)
	unlock, err := config.LockFile(filepath.Join(home, "chatgpt.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, giveUp := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer giveUp()
	done := make(chan error, 1)
	go func() {
		_, err := c.Token(ctx, "")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("it waits for the other session")
	}
	unlock()
	if token, err := c.Token(t.Context(), ""); err != nil || token.IsEmpty() {
		t.Errorf("after it: %v", err)
	}
}

// The clock may be wrong, or OpenAI ends a token before its time.
func TestRefusedChatGPTTokenIsRenewed(t *testing.T) {
	t.Parallel()
	s, _, _, c := signedIn(t)
	before, err := c.Token(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	after, err := c.Token(t.Context(), before.Value())
	if err != nil || after.IsEmpty() || after.Value() == before.Value() {
		t.Errorf("the token is the same: %v, err = %v", after.Value() == before.Value(), err)
	}
	if again, err := c.Token(t.Context(), before.Value()); err != nil || again.Value() != after.Value() || len(s.log) != 2 {
		t.Errorf("it is renewed once more: err = %v, asked for %q", err, s.log)
	}
}

// A refresh token works once, so it is not used up when its successor could not
// be kept.
func TestRenewalThatCannotBeSavedIsNotAsked(t *testing.T) {
	t.Parallel()
	s, _, home, c := signedIn(t)
	expire(t, home)
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if _, err := c.Token(t.Context(), ""); err == nil {
		t.Error("no error")
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if token, err := c.Token(t.Context(), ""); err != nil || token.IsEmpty() || len(s.log) != 2 {
		t.Errorf("the sign-in is lost: %v, asked for %q", err, s.log)
	}
}

func TestClientThatOpenAIForgotIsReplaced(t *testing.T) {
	t.Parallel()
	s, _, _, c := signedIn(t)
	s.refuse = func(w http.ResponseWriter, _ url.Values) bool {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return true
	}
	if err := c.SignIn(t.Context(), s.browse(t)); err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Errorf("err = %v", err)
	}
	s.refuse = nil
	if err := c.SignIn(t.Context(), s.browse(t)); err != nil || s.asked[2].Get("client_id") != "dynamic_agent_client" {
		t.Errorf("err = %v, asked as %s", err, s.asked[2].Get("client_id"))
	}
}

func TestSignOutTellsOpenAIWhateverElseFails(t *testing.T) {
	t.Parallel()
	s, _, home, c := signedIn(t)
	if err := os.WriteFile(filepath.Join(home, "chatgpt-client.yaml"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := c.SignOut(t.Context())
	if err == nil || !strings.Contains(err.Error(), "signed out on this computer") || !strings.Contains(err.Error(), "chatgpt-client.yaml") || len(s.revoked) != 1 {
		t.Errorf("err = %v, %d revoked", err, len(s.revoked))
	}
}

// Otherwise the user would read only that the command was interrupted.
func TestSignOutThatIsInterruptedSaysWhatIsDone(t *testing.T) {
	t.Parallel()
	_, _, _, c := signedIn(t)
	ctx, giveUp := context.WithCancel(t.Context())
	giveUp()
	err := c.SignOut(ctx)
	if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "signed out on this computer, but OpenAI may not know") || c.SignedIn() {
		t.Errorf("err = %v", err)
	}
}

func TestTwoFirstSignInsAreOneComputer(t *testing.T) {
	t.Parallel()
	s, transport := newOpenAI(t)
	home := t.TempDir()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := signin.NewChatGPT(home, transport).SignIn(t.Context(), s.browse(t)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, q := range s.asked {
		if got, want := q.Get("ext_agent_host_id"), s.asked[0].Get("ext_agent_host_id"); got != want {
			t.Fatalf("host ids %s and %s", got, want)
		}
	}
}
