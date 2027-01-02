package signin

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxTokenLifetime = 10 * 365 * 24 * time.Hour
	// renewalMargin is how long before its end a token is renewed, or half of
	// its life when that is shorter.
	renewalMargin   = 30 * time.Second
	formContentType = "application/x-www-form-urlencoded"
)

// How a client that has a secret sends it.
const (
	ClientAuthNone  = "none"
	ClientAuthPost  = "client_secret_post"
	ClientAuthBasic = "client_secret_basic"
)

// redactSignInURL strips userinfo, query parameters and fragments from raw
// before it can be clipped or shown in an error.
func redactSignInURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
		return u.String()
	}
	if strings.ContainsRune(trimmed, '@') {
		return "(invalid url)"
	}
	redacted := httpclient.RedactURL(trimmed)
	if i := strings.IndexAny(redacted, "?#"); i >= 0 {
		redacted = redacted[:i]
	}
	return redacted
}

// PlainURL refuses an address that would send a secret in the clear or whose
// host is not what it looks like.
func PlainURL(raw string) (*url.URL, error) {
	err := config.CheckBaseURL(raw)
	u, parseErr := url.Parse(raw)
	switch {
	case err != nil || parseErr != nil:
		return nil, fmt.Errorf("the sign-in address %s is not https", ui.ClipOneLine(redactSignInURL(raw), 160))
	case u.User != nil || u.Fragment != "" || strings.ContainsFunc(u.Host, func(r rune) bool { return r > '~' }):
		return nil, fmt.Errorf("the sign-in address %s is not a plain one", ui.ClipOneLine(redactSignInURL(raw), 160))
	}
	return u, nil
}

// Refusal is an error that a sign-in server reports in its own words.
type Refusal struct {
	Code, Description string
	Status            int
}

func (e *Refusal) Error() string {
	msg := fmt.Sprintf("the sign-in server answers HTTP %d", e.Status)
	if e.Code != "" {
		msg += ": " + e.Code
	}
	if e.Description != "" {
		msg += " (" + e.Description + ")"
	}
	return msg
}

// readRefusal reads body, which is often a page of text. By the standard "error"
// is a code; some send an object with it.
func readRefusal(status int, body []byte) *Refusal {
	var reply struct {
		Error       json.RawMessage `json:"error"`
		Description string          `json:"error_description"`
	}
	_ = json.Unmarshal(body, &reply)
	r := &Refusal{Description: reply.Description, Status: status}
	if json.Unmarshal(reply.Error, &r.Code) != nil {
		var object struct{ Code, Message string }
		_ = json.Unmarshal(reply.Error, &object)
		r.Code, r.Description = object.Code, cmp.Or(r.Description, object.Message)
	}
	return r
}

// Web sends the requests of a sign-in.
type Web struct {
	Client    *httpclient.WebClient
	UserAgent string
}

// Ask sends one request and decodes the JSON object that answers it, unless out
// is nil.
func (w Web) Ask(ctx context.Context, req httpclient.WebRequest, out any) error {
	if _, err := PlainURL(req.URL); err != nil {
		return err
	}
	if req.Headers == nil {
		req.Headers = make(map[string]string)
	}
	req.Headers["Accept"], req.Headers["User-Agent"], req.NoRedirects = "application/json", w.UserAgent, true
	resp, err := w.Client.Fetch(ctx, req)
	if err != nil {
		return err
	}
	refusal := readRefusal(resp.StatusCode, resp.Body)
	// Some refuse with 200.
	if refusal.Code != "" || resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return refusal
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("%s does not answer with JSON", redactSignInURL(req.URL))
	}
	return nil
}

// post sends form and keeps the secrets in it out of the refusal.
func (w Web) post(ctx context.Context, address string, form url.Values, headers map[string]string, out any) error {
	if headers == nil {
		headers = make(map[string]string)
	}
	headers["Content-Type"] = formContentType
	err := w.Ask(ctx, httpclient.WebRequest{Method: http.MethodPost, URL: address, Headers: headers, Body: []byte(form.Encode())}, out)
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		secrets := postSecrets(form, headers)
		refusal.Code = scrubStrings(refusal.Code, secrets)
		refusal.Description = scrubStrings(refusal.Description, secrets)
	}
	return err
}

func postSecrets(form url.Values, headers map[string]string, extra ...string) []string {
	var vals []string
	add := func(s string) {
		if s == "" {
			return
		}
		vals = append(vals, s)
		if esc := url.QueryEscape(s); esc != s {
			vals = append(vals, esc)
		}
	}
	for _, key := range []string{"code", "code_verifier", "refresh_token", "token", "client_secret"} {
		add(form.Get(key))
	}
	for _, s := range extra {
		add(s)
	}
	if auth := headers["Authorization"]; auth != "" {
		vals = append(vals, auth)
		if b64, ok := strings.CutPrefix(auth, "Basic "); ok && b64 != "" {
			vals = append(vals, b64)
			if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
				if _, pw, ok := strings.Cut(string(raw), ":"); ok && pw != "" {
					add(pw)
					if unesc, err := url.QueryUnescape(pw); err == nil && unesc != pw {
						add(unesc)
					}
				}
			}
		}
	}
	slices.SortFunc(vals, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	return slices.Compact(vals)
}

func scrubStrings(s string, secrets []string) string {
	for _, sec := range secrets {
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return s
}

// Redeem trades the code of an attempt for tokens.
func (w Web) Redeem(ctx context.Context, t config.SignIn, a Attempt, code string) (config.SignIn, error) {
	return w.fetchTokens(ctx, t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {a.Redirect}, "code_verifier": {a.verifier},
	})
}

func (w Web) refresh(ctx context.Context, t config.SignIn) (config.SignIn, error) {
	return w.fetchTokens(ctx, t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.RefreshToken.Value()}})
}

// BasicAuth is the client of t and its secret for an Authorization header.
func BasicAuth(t config.SignIn) string {
	return base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(t.ClientID) + ":" + url.QueryEscape(t.ClientSecret.Value())))
}

func (w Web) fetchTokens(ctx context.Context, t config.SignIn, form url.Values) (config.SignIn, error) {
	headers := make(map[string]string)
	form.Set("resource", t.Resource)
	secret := t.ClientSecret.Value()
	if secret != "" && t.ClientAuth == ClientAuthBasic {
		headers["Authorization"] = "Basic " + BasicAuth(t)
	} else {
		form.Set("client_id", t.ClientID)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	var got struct {
		AccessToken  string      `json:"access_token"`
		TokenType    string      `json:"token_type"`
		ExpiresIn    json.Number `json:"expires_in"`
		RefreshToken string      `json:"refresh_token"`
		Scope        string      `json:"scope"`
	}
	if err := w.post(ctx, t.TokenURL, form, headers, &got); err != nil {
		return t, err
	}
	secrets := postSecrets(form, headers, got.AccessToken, got.RefreshToken)
	if got.AccessToken == "" || !strings.EqualFold(got.TokenType, "bearer") {
		return t, fmt.Errorf("the sign-in server gives no bearer token (type %q)", ui.ClipOneLine(scrubStrings(got.TokenType, secrets), 40))
	}
	if got.RefreshToken != "" {
		t.RefreshToken = config.NewSecret(got.RefreshToken)
	}
	t.AccessToken, t.RenewAt = config.NewSecret(got.AccessToken), time.Time{}
	if s, err := got.ExpiresIn.Float64(); err == nil && s > 0 && !t.RefreshToken.IsEmpty() {
		life := time.Duration(min(s, maxTokenLifetime.Seconds()) * float64(time.Second))
		t.RenewAt = time.Now().Add(life - min(renewalMargin, life/2))
	}
	if got.Scope != "" {
		t.Scope = scrubStrings(got.Scope, secrets)
	}
	return t, nil
}

// Store keeps a sign-in in a file that all kode processes share.
type Store struct {
	Path string
	// Definition is that of the MCP server the sign-in is for, if it is for one.
	Definition string
	// Web returns the client that renews the sign-in.
	Web func(context.Context) (Web, error)
	// Saw gets each sign-in before anything can quote its secrets.
	Saw func(config.SignIn)
}

// Token returns the access token to send, or "" when there is no sign-in. It is
// not ok when the token has to be renewed first, or is refused: one that the
// server did not take. The file is read each time, so what another session does
// to it counts here.
func (s Store) Token(refused string) (token string, ok bool, err error) {
	t, err := config.LoadSignIn(s.Path, s.Definition)
	if err != nil || t.AccessToken.IsEmpty() {
		return "", err == nil, err
	}
	s.Saw(t)
	return t.AccessToken.Value(), fresh(t, refused), nil
}

func fresh(t config.SignIn, refused string) bool {
	return t.AccessToken.Value() != refused && (t.RenewAt.IsZero() || time.Now().Before(t.RenewAt))
}

// endOfSignIn are the refusals of a refresh token that no later try changes, by
// the standard, of GitHub and of OpenAI.
var endOfSignIn = []string{
	"invalid_grant", "invalid_client", "bad_refresh_token",
	"invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused",
}

// Renew trades the refresh token for new tokens and returns the access token,
// or "" when that is the end of the sign-in. Once it is sent, ctx does not stop
// it: the server may have used it up already.
func (s Store) Renew(ctx context.Context, refused string) (string, error) {
	// One refresh at a time: a refresh token often works only once.
	unlock, err := lockFile(ctx, s.Path)
	if err != nil {
		return "", err
	}
	defer unlock()
	t, err := config.LoadSignIn(s.Path, s.Definition)
	if err != nil || t.AccessToken.IsEmpty() || ctx.Err() != nil {
		return "", errors.Join(err, ctx.Err())
	}
	s.Saw(t) // what follows may quote it
	if fresh(t, refused) {
		return t.AccessToken.Value(), nil
	}
	if !t.RefreshToken.IsEmpty() {
		web, err := s.Web(ctx)
		if err != nil {
			return "", err
		}
		if err := config.SaveSignIn(s.Path, t); err != nil {
			return "", err // the next tokens would be lost, and these are used up
		}
		next, err := web.refresh(context.WithoutCancel(ctx), t)
		if err == nil {
			s.Saw(next)
			return next.AccessToken.Value(), config.SaveSignIn(s.Path, next)
		}
		if refusal, ok := errors.AsType[*Refusal](err); !ok || !slices.Contains(endOfSignIn, refusal.Code) {
			return "", fmt.Errorf("renew the sign-in: %w", err)
		}
	}
	if err := os.Remove(s.Path); err != nil {
		return "", fmt.Errorf("delete the sign-in: %w", err)
	}
	return "", nil
}

// lockFile is config.LockFile for a caller that may give up: another session
// holds the lock while a sign-in server takes its time.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	type outcome struct {
		unlock func()
		err    error
	}
	got := make(chan outcome)
	go func() {
		defer crash.Recover()
		unlock, err := config.LockFile(path)
		select {
		case got <- outcome{unlock, err}:
		case <-ctx.Done():
			if err == nil {
				unlock()
			}
		}
	}()
	select {
	case o := <-got:
		if ctx.Err() == nil || o.err != nil {
			return o.unlock, o.err
		}
		o.unlock() // both came at the same moment
		return nil, ctx.Err()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Forget deletes the sign-in at path and returns what it was. It is empty when
// there was none, or a damaged one.
func Forget(path string) (t config.SignIn, had bool, err error) {
	if _, err := os.Lstat(filepath.Dir(path)); path == "" || errors.Is(err, fs.ErrNotExist) {
		return t, false, nil // nobody ever signed in
	}
	unlock, err := config.LockFile(path) // a refresh in flight would write it again
	if err != nil {
		return t, false, err
	}
	defer unlock()
	t, _ = config.LoadSignIn(path, "")
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return t, false, nil
	}
	if err != nil {
		return t, false, fmt.Errorf("delete the sign-in: %w", err)
	}
	return t, true, nil
}
