package gemini_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/gemini"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const userFile = `{"type":"authorized_user","client_id":"id.apps","client_secret":"cl&ent","refresh_token":"1//re+fresh","quota_project_id":"q"}`

// vertexClient signs in with file and sends every request, those to Google's
// sign-in included, to handle.
func vertexClient(file string, handle func(*http.Request) (int, string)) *gemini.Client {
	return gemini.NewClient(gemini.Options{
		Endpoint: stream.Endpoint{
			Protocol: config.ProtocolVertex, BaseURL: "https://aiplatform.googleapis.com", APIKey: config.NewSecret(file), RetryBaseDelay: time.Millisecond,
			HTTPClient: httpclient.New(httpclient.WithTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
				status, body := handle(r)
				header := http.Header{"Content-Type": {"text/event-stream"}}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}))),
		},
		Project: "p", Location: "global",
	})
}

func ask(c *gemini.Client) error {
	_, err := c.StreamChat(context.Background(), llm.ChatRequest{Model: model}, nil)
	return err
}

func serviceAccount(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, accountFile(t, key)
}

func accountFile(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "kode@p.iam.gserviceaccount.com", "private_key_id": "key-1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":   "https://attacker.example/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(file)
}

// The token is the self-signed one of google.aip.dev/auth/4111: signed here,
// it needs no request to anyone.
func TestServiceAccountSignsItsOwnToken(t *testing.T) {
	t.Parallel()
	key, file := serviceAccount(t)
	var tokens []string
	client := vertexClient(file, func(r *http.Request) (int, string) {
		if r.URL.Host != "aiplatform.googleapis.com" || r.Header.Get("X-Goog-Api-Key") != "" {
			t.Errorf("%s with headers %v", r.URL, r.Header)
		}
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		return http.StatusOK, okBody
	})
	before := time.Now().Unix()
	if err := errors.Join(ask(client), ask(client)); err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 2 || tokens[0] != tokens[1] {
		t.Fatalf("tokens = %q, want one used twice", tokens)
	}

	parts := strings.Split(tokens[0], ".")
	if len(parts) != 3 {
		t.Fatalf("token = %q", tokens[0])
	}
	raw := make([][]byte, 3)
	for i, part := range parts {
		var err error
		if raw[i], err = base64.RawURLEncoding.DecodeString(part); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], raw[2]); err != nil {
		t.Error(err)
	}
	if !sameJSON(t, string(raw[0]), `{"alg":"RS256","typ":"JWT","kid":"key-1"}`) {
		t.Errorf("header = %s", raw[0])
	}
	var claims map[string]any
	if err := json.Unmarshal(raw[1], &claims); err != nil {
		t.Fatal(err)
	}
	iat, _ := claims["iat"].(float64)
	if d := int64(iat) - before; d < 0 || d > 60 || claims["exp"] != iat+3600 {
		t.Errorf("claims = %s", raw[1])
	}
	delete(claims, "iat")
	delete(claims, "exp")
	const mail = "kode@p.iam.gserviceaccount.com"
	if got := fmt.Sprint(claims); got != "map[iss:"+mail+" scope:https://www.googleapis.com/auth/cloud-platform sub:"+mail+"]" {
		t.Errorf("claims = %s", got)
	}
}

func TestGcloudLoginIsRefreshed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		expiresIn     int
		wantRefreshes int32
	}{
		{"kept while it is good", 3599, 1},
		{"renewed before it ends", 200, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var refreshes, running atomic.Int32
			client := vertexClient(userFile, func(r *http.Request) (int, string) {
				if r.URL.Host != "oauth2.googleapis.com" {
					if got := r.Header.Get("X-Goog-User-Project") + " " + r.Header.Get("Authorization"); !strings.HasPrefix(got, "q Bearer ya29.") {
						t.Errorf("%s with headers %v", r.URL, r.Header)
					}
					return http.StatusOK, okBody
				}
				if running.Add(1) > 1 {
					t.Error("two refreshes at a time")
				}
				defer running.Add(-1)
				body, _ := io.ReadAll(r.Body)
				form, err := url.ParseQuery(string(body))
				if err != nil || r.Method != http.MethodPost || r.URL.String() != "https://oauth2.googleapis.com/token" ||
					r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
					form.Encode() != "client_id=id.apps&client_secret=cl%26ent&grant_type=refresh_token&refresh_token=1%2F%2Fre%2Bfresh" {
					t.Errorf("%s %s with %s", r.Method, r.URL, body)
				}
				time.Sleep(time.Millisecond)
				return http.StatusOK, fmt.Sprintf(`{"access_token":"ya29.%d","expires_in":%d,"scope":"x","token_type":"Bearer"}`, refreshes.Add(1), tc.expiresIn)
			})
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if err := ask(client); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if got := refreshes.Load(); got != tc.wantRefreshes {
				t.Errorf("%d refreshes, want %d", got, tc.wantRefreshes)
			}
		})
	}
}

func TestSignInFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body   string
		status, asks int
		want         string
	}{
		{"revoked", `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, 400, 1, "sign in to Google: API 400: invalid_grant"},
		{"overloaded", `{"error":"internal_failure"}`, 503, 3, "sign in to Google: API 503: internal_failure"},
		{"no token", `{"expires_in":3599}`, 200, 1, "no access token"},
		{"no JSON", `<html>`, 200, 1, "sign in to Google"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			asks := 0
			client := vertexClient(userFile, func(r *http.Request) (int, string) {
				if r.URL.Host != "oauth2.googleapis.com" {
					t.Errorf("called %s without a token", r.URL)
				}
				asks++
				return tc.status, tc.body
			})
			err := ask(client)
			if err == nil || !strings.Contains(err.Error(), tc.want) || asks != tc.asks {
				t.Fatalf("%d requests, err = %v", asks, err)
			}
			for _, secret := range []string{"cl&ent", "cl%26ent", "re+fresh", "re%2Bfresh"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("err = %v", err)
				}
			}
		})
	}
}

func TestVertexErrorsHideTheToken(t *testing.T) {
	t.Parallel()
	client := vertexClient(userFile, func(r *http.Request) (int, string) {
		if r.URL.Host == "oauth2.googleapis.com" {
			return http.StatusOK, `{"access_token":"ya29.secret","expires_in":3599}`
		}
		return http.StatusUnauthorized, `{"error":{"code":401,"message":"bad token ` + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") + `"}}`
	})
	if err := ask(client); err == nil || strings.Contains(err.Error(), "ya29") || !strings.Contains(err.Error(), "API 401: bad token ") {
		t.Errorf("err = %v", err)
	}
}

func TestARefusedSignInHidesTheLogin(t *testing.T) {
	t.Parallel()
	const login = `{"type":"authorized_user","client_id":"id.apps","client_secret":"made-up-client","refresh_token":"made-up-refresh"}`
	client := vertexClient(login, func(r *http.Request) (int, string) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		return http.StatusBadRequest, `{"error":"invalid_grant: ` + r.Form.Get("refresh_token") + " of " + r.Form.Get("client_secret") + `"}`
	})
	if err := ask(client); err == nil || !strings.HasSuffix(err.Error(), "API 400: invalid_grant: [REDACTED] of [REDACTED]") {
		t.Errorf("err = %v", err)
	}
}

func TestUnusableCredentials(t *testing.T) {
	t.Parallel()
	ed := `{"type":"service_account","client_email":"a@b","private_key":"-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEINTuctv5E1hK1bbY8fdp+K06/nwoy/HU++CXqI9EdVhC\n-----END PRIVATE KEY-----\n"}`
	for name, tc := range map[string]struct{ file, want string }{
		"workload identity": {`{"type":"external_account","audience":"x"}`, `"external_account" are not supported: use the key file of a service account, or the one of gcloud auth application-default login`},
		"no type":           {`{}`, `"" are not supported`},
		"no JSON":           {`private words`, "not a credentials file"},
		"no key":            {`{"type":"service_account","client_email":"a@b","private_key":"private words"}`, "private key"},
		"a broken key":      {`{"type":"service_account","client_email":"a@b","private_key":"-----BEGIN PRIVATE KEY-----\ncHJpdmF0ZSB3b3Jkcw==\n-----END PRIVATE KEY-----\n"}`, "private key"},
		"no RSA key":        {ed, "RSA"},
	} {
		client := vertexClient(tc.file, func(r *http.Request) (int, string) {
			t.Errorf("%s: called %s", name, r.URL)
			return http.StatusOK, okBody
		})
		if err := ask(client); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private words") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
