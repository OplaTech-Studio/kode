package gemini

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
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
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	tokenURL   = "https://oauth2.googleapis.com/token"
	cloudScope = "https://www.googleapis.com/auth/cloud-platform"
	tokenLife  = time.Hour // the longest that Google allows
	// renewalMargin is how long before its end a token is renewed, so that none
	// ends on the way.
	renewalMargin  = 5 * time.Minute
	refreshTimeout = 30 * time.Second
	maxTokenBytes  = 64 << 10
)

// credentials is a file that Google's tools write: the key of a service account
// or the login of gcloud.
type credentials struct {
	Type string `json:"type"`

	ClientEmail  string `json:"client_email"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`

	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	// QuotaProject is the project a login counts against. A service account
	// has its own.
	QuotaProject string `json:"quota_project_id"`
}

// tokenSource makes the tokens of Vertex AI from a credentials file.
type tokenSource struct {
	credentials config.Secret
	client      *httpclient.Client

	mu    sync.Mutex // held during a refresh too, so that there is one at a time
	token config.Secret
	renew time.Time
	// quotaProject goes with the token of a login.
	quotaProject string
}

func (s *tokenSource) get(ctx context.Context) (token config.Secret, quotaProject string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.renew) {
		return s.token, s.quotaProject, nil
	}
	fresh, life, err := s.fetch(ctx)
	if err != nil {
		return config.Secret{}, "", err
	}
	// Round(0) leaves the wall clock only: the other one stands still while the
	// computer sleeps, and the token does not.
	s.token, s.renew = config.NewSecret(fresh), time.Now().Round(0).Add(life-renewalMargin)
	return s.token, s.quotaProject, nil
}

func (s *tokenSource) fetch(ctx context.Context) (token string, life time.Duration, err error) {
	if s.credentials.IsEmpty() {
		return "", 0, fmt.Errorf("%w: kode read no credentials file for Vertex AI; set credentials_file of the provider or GOOGLE_APPLICATION_CREDENTIALS "+
			"to the path of a service account's key file, or of the one of gcloud auth application-default login", llm.ErrNoAPIKey)
	}
	var c credentials
	if json.Unmarshal([]byte(s.credentials.Value()), &c) != nil {
		return "", 0, errors.New("sign in to Google: not a credentials file: it holds no JSON object") // the cause may quote a secret
	}
	switch c.Type {
	case "service_account":
		token, err = c.sign(time.Now())
		life = tokenLife
	case "authorized_user":
		token, life, err = c.refresh(ctx, s.client)
		s.quotaProject = c.QuotaProject
	default:
		err = fmt.Errorf("credentials of type %q are not supported: use the key file of a service account, or the one of gcloud auth application-default login", c.Type)
	}
	if err != nil {
		return "", 0, fmt.Errorf("sign in to Google: %w", err)
	}
	return token, life, nil
}

// sign makes the token that a service account signs itself, which Google takes
// in place of one from its token server: https://google.aip.dev/auth/4111.
func (c credentials) sign(now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(c.PrivateKey))
	if block == nil {
		return "", errors.New("the file of the service account has no private key")
	}
	// x509.ParsePKCS8PrivateKey would add 200 KB of other kinds of keys to kode.
	var pkcs8 struct {
		Version   int
		Algorithm asn1.RawValue
		Key       []byte
	}
	if _, err := asn1.Unmarshal(block.Bytes, &pkcs8); err != nil {
		return "", fmt.Errorf("read the private key of the service account: %w", err)
	}
	key, err := x509.ParsePKCS1PrivateKey(pkcs8.Key)
	if err != nil {
		return "", fmt.Errorf("the private key of the service account is no RSA key: %w", err)
	}
	header, err := encodeSegment(map[string]any{"alg": "RS256", "typ": "JWT", "kid": c.PrivateKeyID})
	if err != nil {
		return "", err
	}
	claims, err := encodeSegment(map[string]any{
		"iss": c.ClientEmail, "sub": c.ClientEmail, "scope": cloudScope, "iat": now.Unix(), "exp": now.Add(tokenLife).Unix(),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(header + "." + claims))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return header + "." + claims + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func encodeSegment(v map[string]any) (string, error) {
	raw, err := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

// refresh gets a new token for the login of gcloud.
func (c credentials) refresh(ctx context.Context, client *httpclient.Client) (token string, life time.Duration, err error) {
	form := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}, "refresh_token": {c.RefreshToken},
	}.Encode()
	var got struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	err = httpclient.Retry(ctx, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBytes))
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return httpclient.NewStatusError(resp, stream.Redact(string(body), config.NewSecret(c.ClientSecret), config.NewSecret(c.RefreshToken)))
		}
		return json.Unmarshal(body, &got)
	})
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return "", 0, llm.NewAPIError(status, "")
	}
	if err == nil && got.AccessToken == "" {
		err = errors.New("the answer has no access token")
	}
	return got.AccessToken, time.Duration(got.ExpiresIn) * time.Second, err
}
