package signin_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/signin"
)

func newFakeTokenServer(t *testing.T, handler http.HandlerFunc) (signin.Web, string) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	wc := httpclient.NewWebClient(httpclient.WebOptions{
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		LookupAddr: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})
	return signin.Web{Client: wc, UserAgent: "kode"}, "https://auth.example/token"
}

// Secrets sent to a token endpoint (code, verifier, client_secret and Basic
// header) must be scrubbed from both Refusal.Code and Refusal.Description, and
// before clipping unexpected token types.
func TestWebRedeemScrubsRefusalCodeAndBasicAuthSecrets(t *testing.T) {
	t.Parallel()
	const (
		authCode     = "auth-code-SECRET-1111"
		clientSecret = "cli+secret/VAL=9999"
	)
	si := config.SignIn{
		Resource:     "https://api.example/v1",
		ClientID:     "client-1",
		ClientSecret: config.NewSecret(clientSecret),
		ClientAuth:   signin.ClientAuthBasic,
	}
	basic := signin.BasicAuth(si)
	escapedSecret := url.QueryEscape(clientSecret)

	// Run one real Visit to get an Attempt with a populated PKCE verifier.
	attempt, _, err := signin.Visit(t.Context(), 0, func(a signin.Attempt) (string, error) {
		return a.Page("https://auth.example/authorize", si.ClientID, nil)
	}, func(ctx context.Context, address string) {
		u, _ := url.Parse(address)
		q := u.Query()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, q.Get("redirect_uri")+"?state="+url.QueryEscape(q.Get("state"))+"&code="+authCode, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	})
	if err != nil {
		t.Fatalf("Visit: %v", err)
	}

	t.Run("refusal code and description", func(t *testing.T) {
		t.Parallel()
		var gotVerifier string
		web, tokenURL := newFakeTokenServer(t, func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			gotVerifier = r.PostForm.Get("code_verifier")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant:" + r.PostForm.Get("code") + ":" + gotVerifier + ":" + clientSecret + ":" + basic,
				"error_description": "desc:" + r.Header.Get("Authorization") + ":" + clientSecret + ":" + escapedSecret,
			})
		})
		cfg := si
		cfg.TokenURL = tokenURL
		_, err := web.Redeem(t.Context(), cfg, attempt, authCode)
		if err == nil {
			t.Fatal("Redeem succeeded on HTTP 400")
		}
		if gotVerifier == "" {
			t.Fatal("server did not receive code_verifier")
		}
		for _, secret := range []string{authCode, gotVerifier, clientSecret, escapedSecret, basic} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaked secret %q: %s", secret, err.Error())
			}
		}
	})

	t.Run("non-bearer token_type clipped after scrubbing", func(t *testing.T) {
		t.Parallel()
		web, tokenURL := newFakeTokenServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "tok-1",
				"token_type":   strings.Repeat("t", 25) + clientSecret,
			})
		})
		cfg := si
		cfg.TokenURL = tokenURL
		_, err := web.Redeem(t.Context(), cfg, attempt, authCode)
		if err == nil {
			t.Fatal("Redeem succeeded with non-bearer token_type")
		}
		if strings.Contains(err.Error(), "cli+secret") {
			t.Errorf("error leaked clipped client_secret: %s", err.Error())
		}
	})
	t.Run("scope scrubbed of access token and client secret", func(t *testing.T) {
		t.Parallel()
		const accessTok = "access-tok-SECRET-5555"
		web, tokenURL := newFakeTokenServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": accessTok,
				"token_type":   "Bearer",
				"scope":        "read " + accessTok + " " + clientSecret,
			})
		})
		cfg := si
		cfg.TokenURL = tokenURL
		got, err := web.Redeem(t.Context(), cfg, attempt, authCode)
		if err != nil {
			t.Fatalf("Redeem: %v", err)
		}
		for _, sec := range []string{accessTok, clientSecret} {
			if strings.Contains(got.Scope, sec) {
				t.Errorf("Scope leaked %q: %q", sec, got.Scope)
			}
		}
	})
}

func TestPlainURLRedactsUserinfoCredentials(t *testing.T) {
	t.Parallel()
	const pw = "super-secret-pw-123456"
	for _, raw := range []string{
		"https://alice:" + pw + "@auth.example/authorize",
		"http://alice:" + pw + "@auth.example/authorize",
		"https://" + strings.Repeat("a", 130) + ":" + pw + "@auth.example/authorize",
		"http://auth.example/authorize?token=" + pw,
		"https://auth.example/authorize#access_token=" + pw,
		"http://auth.example/" + strings.Repeat("p", 125) + "?token=" + pw,
	} {
		_, err := signin.PlainURL(raw)
		if err == nil {
			t.Fatalf("PlainURL(%q) succeeded", raw)
		}
		if strings.Contains(err.Error(), "super-secret") {
			t.Errorf("PlainURL(%q) leaked password: %v", raw, err)
		}
	}
}
