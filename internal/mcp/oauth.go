package mcp

// Signing in to an MCP server over HTTP with OAuth 2.1: finding the sign-in
// server, registering kode there and trading codes and refresh tokens for access
// tokens. Everything read here comes from servers kode does not trust.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxOAuthReplyBytes = 1 << 20
	maxTokenLifetime   = 10 * 365 * 24 * time.Hour
	// renewalMargin is how long before its end a token is renewed, or half of
	// its life when that is shorter.
	renewalMargin   = 30 * time.Second
	formContentType = "application/x-www-form-urlencoded"
)

// How a client that has a secret sends it.
const (
	clientAuthNone  = "none"
	clientAuthPost  = "client_secret_post"
	clientAuthBasic = "client_secret_basic"
)

// challenge is what a server says about signing in when it refuses a request.
type challenge struct {
	metadataURL string
	scope       string
	missing     bool // the sign-in lacks scope
}

var challengeParam = regexp.MustCompile(`(?i)(?:^|[\s,])(resource_metadata|scope|error)\s*=\s*(?:"([^"]*)"|([^\s,"]+))`)

func parseChallenge(h http.Header) challenge {
	var c challenge
	for _, v := range h.Values("WWW-Authenticate") {
		for _, p := range challengeParam.FindAllStringSubmatch(v, -1) {
			val := p[2] + p[3]
			switch strings.ToLower(p[1]) {
			case "resource_metadata":
				c.metadataURL = val
			case "scope":
				c.scope = val
			case "error":
				c.missing = val == "insufficient_scope"
			}
		}
	}
	return c
}

// protectedResource is the metadata of an MCP server (RFC 9728).
type protectedResource struct {
	Resource string   `json:"resource"`
	Servers  []string `json:"authorization_servers"`
	Scopes   []string `json:"scopes_supported"`
}

// signInServer is the metadata of an authorization server (RFC 8414).
type signInServer struct {
	Issuer       string   `json:"issuer"`
	AuthorizeURL string   `json:"authorization_endpoint"`
	TokenURL     string   `json:"token_endpoint"`
	RegisterURL  string   `json:"registration_endpoint"`
	Challenges   []string `json:"code_challenge_methods_supported"`
	ClientAuths  []string `json:"token_endpoint_auth_methods_supported"`
	Scopes       []string `json:"scopes_supported"`
	SendsIssuer  bool     `json:"authorization_response_iss_parameter_supported"`
}

// signInPlace is where and for what to sign in.
type signInPlace struct {
	signInServer
	resource string // that the tokens are for
	scope    string
}

// oauthWeb sends the requests of a sign-in to one MCP server.
type oauthWeb struct {
	web    *httpclient.WebClient
	server *url.URL
}

// plainURL refuses an address that would send a secret in the clear or whose
// host is not what it looks like.
func plainURL(raw string) (*url.URL, error) {
	err := config.CheckBaseURL(raw)
	u, parseErr := url.Parse(raw)
	switch {
	case err != nil || parseErr != nil:
		return nil, fmt.Errorf("the sign-in address %s is not https", ui.ClipOneLine(raw, 160))
	case u.User != nil || u.Fragment != "" || strings.ContainsFunc(u.Host, func(r rune) bool { return r > '~' }):
		return nil, fmt.Errorf("the sign-in address %s is not a plain one", ui.ClipOneLine(raw, 160))
	}
	return u, nil
}

// checkURL is plainURL and refuses an address that kode may not send requests to
// for this server. The browser is not sent there either.
func (w oauthWeb) checkURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := plainURL(raw)
	if err != nil {
		return nil, err
	}
	if _, err := w.web.CheckURL(ctx, raw); err != nil {
		return nil, fmt.Errorf("the sign-in address %s is not for this MCP server: %w", ui.ClipOneLine(raw, 160), err)
	}
	return u, nil
}

func origin(u *url.URL) string { return strings.ToLower(u.Scheme + "://" + u.Host) }

// oauthRefusal is an error that a sign-in server reports in its own words.
type oauthRefusal struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
	status      int
}

func (e *oauthRefusal) Error() string {
	msg := fmt.Sprintf("the sign-in server answers HTTP %d", e.status)
	if e.Code != "" {
		msg += ": " + e.Code
	}
	if e.Description != "" {
		msg += " (" + e.Description + ")"
	}
	return msg
}

// ask sends one request and decodes the JSON object that answers it. It follows
// no redirect.
func (w oauthWeb) ask(ctx context.Context, req httpclient.WebRequest, out any) error {
	if _, err := plainURL(req.URL); err != nil {
		return err
	}
	if req.Headers == nil {
		req.Headers = make(map[string]string)
	}
	req.Headers["Accept"], req.Headers["User-Agent"] = "application/json", mcpHTTPUserAgent
	resp, err := w.web.Fetch(ctx, req)
	if err != nil {
		return err
	}
	refusal := &oauthRefusal{status: resp.StatusCode}
	_ = json.Unmarshal(resp.Body, refusal) // often a page of text
	// Some refuse with 200.
	if refusal.Code != "" || resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return refusal
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("%s does not answer with JSON", httpclient.RedactURL(req.URL))
	}
	return nil
}

// firstOf returns the first JSON document there is at addresses.
func firstOf[T any](ctx context.Context, w oauthWeb, addresses ...string) (T, error) {
	var last error
	for _, address := range slices.Compact(addresses) {
		var doc T
		err := w.ask(ctx, httpclient.WebRequest{URL: address}, &doc)
		if err == nil || ctx.Err() != nil {
			return doc, err
		}
		last = err
	}
	var none T
	return none, last
}

// find locates the sign-in server of the MCP server, which announces it in its
// own metadata or, by the first version of the protocol, is one itself.
func (w oauthWeb) find(ctx context.Context, c challenge) (signInPlace, error) {
	path := strings.TrimRight(w.server.EscapedPath(), "/")
	wellKnown := origin(w.server) + "/.well-known/oauth-protected-resource"
	addresses := []string{wellKnown + path, wellKnown}
	if u, err := url.Parse(c.metadataURL); err == nil && c.metadataURL != "" && origin(u) == origin(w.server) {
		addresses = slices.Insert(addresses, 0, c.metadataURL)
	}
	res, err := firstOf[protectedResource](ctx, w, addresses...)
	place := signInPlace{resource: cmp.Or(res.Resource, origin(w.server)+path)}
	switch {
	case ctx.Err() != nil:
		return place, ctx.Err()
	case !w.isPartOf(place.resource):
		err = fmt.Errorf("the server describes the resource %q instead of itself", ui.ClipOneLine(res.Resource, 160))
	case err != nil || len(res.Servers) == 0:
		place.signInServer, err = w.legacyServer(ctx)
	default:
		// ponytail: the first one; ask which when a server with several turns up
		place.signInServer, err = w.issuedBy(ctx, res.Servers[0])
	}
	if err != nil {
		return place, fmt.Errorf("find out where to sign in: %w", err)
	}
	place.scope = c.scope
	if place.scope == "" {
		place.scope = strings.Join(res.Scopes, " ")
	}
	if place.scope != "" && slices.Contains(place.Scopes, "offline_access") {
		place.scope = mergeScopes(place.scope, "offline_access") // else some give no refresh token
	}
	return place, nil
}

// isPartOf reports whether the MCP server lies within resource.
func (w oauthWeb) isPartOf(resource string) bool {
	u, err := url.Parse(resource)
	return err == nil && origin(u) == origin(w.server) &&
		strings.HasPrefix(w.server.EscapedPath()+"/", strings.TrimRight(u.EscapedPath(), "/")+"/")
}

func mergeScopes(scopes ...string) string {
	all := strings.Fields(strings.Join(scopes, " "))
	slices.Sort(all)
	return strings.Join(slices.Compact(all), " ")
}

// otherIssuer is the refusal of metadata that names another issuer than the one
// it was asked for: with it, one server could pass for another.
type otherIssuer struct{ claimed string }

func (e otherIssuer) Error() string {
	return fmt.Sprintf("the sign-in server calls itself %q", ui.ClipOneLine(e.claimed, 160))
}

// legacyServer reads the metadata that the MCP server has at its own origin. A
// server that names another issuer there gets that one's own word for it.
func (w oauthWeb) legacyServer(ctx context.Context) (signInServer, error) {
	found, err := w.issuedBy(ctx, origin(w.server))
	var other otherIssuer
	if errors.As(err, &other) {
		return w.issuedBy(ctx, other.claimed)
	}
	return found, err
}

func (w oauthWeb) issuedBy(ctx context.Context, issuer string) (signInServer, error) {
	u, err := plainURL(issuer)
	if err != nil {
		return signInServer{}, err
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	wellKnown := origin(u) + "/.well-known/"
	s, err := firstOf[signInServer](ctx, w,
		wellKnown+"oauth-authorization-server"+path, wellKnown+"openid-configuration"+path, origin(u)+path+"/.well-known/openid-configuration")
	switch {
	case err != nil:
		return s, err
	case strings.TrimRight(s.Issuer, "/") != strings.TrimRight(issuer, "/"):
		return s, otherIssuer{s.Issuer}
	case !slices.Contains(s.Challenges, "S256"):
		return s, errors.New("the sign-in server does not support PKCE with S256")
	}
	for _, endpoint := range []string{s.AuthorizeURL, s.TokenURL} {
		if _, err := w.checkURL(ctx, endpoint); err != nil {
			return s, err
		}
	}
	return s, nil
}

// register makes kode known to the sign-in server, unless the user has.
func (w oauthWeb) register(ctx context.Context, at signInPlace, clientID, redirect string) (config.MCPTokens, error) {
	t := config.MCPTokens{TokenURL: at.TokenURL, Resource: at.resource, Scope: at.scope, ClientID: clientID, ClientAuth: clientAuthNone}
	if clientID != "" {
		return t, nil
	}
	if at.RegisterURL == "" {
		return t, errors.New("the sign-in server lets no client register itself: register an application there and set its id as oauth.client_id of the server")
	}
	if len(at.ClientAuths) > 0 && !slices.Contains(at.ClientAuths, clientAuthNone) {
		t.ClientAuth = clientAuthBasic
		if !slices.Contains(at.ClientAuths, clientAuthBasic) {
			t.ClientAuth = clientAuthPost
		}
	}
	body, err := json.Marshal(map[string]any{
		"client_name": "kode", "application_type": "native", "redirect_uris": []string{redirect},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": t.ClientAuth,
	})
	if err != nil {
		return t, err
	}
	var got struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
		Auth   string `json:"token_endpoint_auth_method"`
	}
	if err := w.ask(ctx, httpclient.WebRequest{
		Method: http.MethodPost, URL: at.RegisterURL, Body: body, Headers: map[string]string{"Content-Type": "application/json"},
	}, &got); err != nil {
		return t, fmt.Errorf("register kode: %w", err)
	}
	if got.ID == "" {
		return t, errors.New("register kode: the sign-in server gives no client id")
	}
	t.ClientID, t.ClientSecret = got.ID, config.NewSecret(got.Secret)
	if got.Auth != "" {
		t.ClientAuth = got.Auth
	}
	return t, nil
}

// signInAttempt is one trip of the user to the sign-in page.
type signInAttempt struct {
	state, verifier, redirect string
}

func newSignInAttempt(redirect string) signInAttempt {
	return signInAttempt{state: rand.Text(), verifier: rand.Text() + rand.Text(), redirect: redirect}
}

// page is the address of the sign-in page for the attempt.
func (a signInAttempt) page(at signInPlace, clientID string) (string, error) {
	u, err := url.Parse(at.AuthorizeURL)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(a.verifier))
	q := u.Query()
	for k, v := range map[string]string{
		"response_type": "code", "client_id": clientID, "redirect_uri": a.redirect, "state": a.state, "resource": at.resource,
		"code_challenge": base64.RawURLEncoding.EncodeToString(hash[:]), "code_challenge_method": "S256",
	} {
		q.Set(k, v)
	}
	if at.scope != "" {
		q.Set("scope", at.scope)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// redeem trades the code of an attempt for tokens.
func (w oauthWeb) redeem(ctx context.Context, t config.MCPTokens, a signInAttempt, code string) (config.MCPTokens, error) {
	return w.fetchTokens(ctx, t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {a.redirect}, "code_verifier": {a.verifier},
	})
}

func (w oauthWeb) refresh(ctx context.Context, t config.MCPTokens) (config.MCPTokens, error) {
	return w.fetchTokens(ctx, t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.RefreshToken.Value()}})
}

// basicAuth is the client of t and its secret for an Authorization header.
func basicAuth(t config.MCPTokens) string {
	return base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(t.ClientID) + ":" + url.QueryEscape(t.ClientSecret.Value())))
}

func (w oauthWeb) fetchTokens(ctx context.Context, t config.MCPTokens, form url.Values) (config.MCPTokens, error) {
	headers := map[string]string{"Content-Type": formContentType}
	form.Set("resource", t.Resource)
	secret := t.ClientSecret.Value()
	if secret != "" && t.ClientAuth == clientAuthBasic {
		headers["Authorization"] = "Basic " + basicAuth(t)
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
	if err := w.ask(ctx, httpclient.WebRequest{Method: http.MethodPost, URL: t.TokenURL, Headers: headers, Body: []byte(form.Encode())}, &got); err != nil {
		return t, err
	}
	if got.AccessToken == "" || !strings.EqualFold(got.TokenType, "bearer") {
		return t, fmt.Errorf("the sign-in server gives no bearer token (type %q)", ui.ClipOneLine(got.TokenType, 40))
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
		t.Scope = got.Scope
	}
	return t, nil
}
