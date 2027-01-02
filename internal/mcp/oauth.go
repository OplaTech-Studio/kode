package mcp

// Signing in to an MCP server over HTTP with OAuth 2.1: finding the sign-in
// server and registering kode there. Everything read here comes from servers kode does not trust.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxOAuthReplyBytes = 1 << 20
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
	signin.Web
	server *url.URL
	scrub  func(string) string
}

// checkURL is signin.PlainURL and refuses an address that kode may not send requests to
// for this server. The browser is not sent there either.
func (w oauthWeb) checkURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := signin.PlainURL(raw)
	if err != nil {
		return nil, err
	}
	if _, err := w.Client.CheckURL(ctx, raw); err != nil {
		return nil, fmt.Errorf("the sign-in address %s is not for this MCP server: %w", ui.ClipOneLine(applyScrub(w.scrub, httpclient.RedactURL(raw)), 160), err)
	}
	return u, nil
}

func origin(u *url.URL) string { return strings.ToLower(u.Scheme + "://" + u.Host) }

// firstOf returns the first JSON document there is at addresses.
func firstOf[T any](ctx context.Context, w oauthWeb, addresses ...string) (T, error) {
	var last error
	for _, address := range slices.Compact(addresses) {
		var doc T
		err := w.Ask(ctx, httpclient.WebRequest{URL: address}, &doc)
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
		err = fmt.Errorf("the server describes the resource %q instead of itself", ui.ClipOneLine(applyScrub(w.scrub, res.Resource), 160))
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
type otherIssuer struct{ claimed, shown string }

func (e otherIssuer) Error() string {
	return fmt.Sprintf("the sign-in server calls itself %q", ui.ClipOneLine(cmp.Or(e.shown, e.claimed), 160))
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
	u, err := signin.PlainURL(issuer)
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
		return s, otherIssuer{claimed: s.Issuer, shown: applyScrub(w.scrub, s.Issuer)}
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
func (w oauthWeb) register(ctx context.Context, at signInPlace, clientID, redirect string) (config.SignIn, error) {
	t := config.SignIn{TokenURL: at.TokenURL, Resource: at.resource, Scope: at.scope, ClientID: clientID, ClientAuth: signin.ClientAuthNone}
	if clientID != "" {
		return t, nil
	}
	if at.RegisterURL == "" {
		return t, errors.New("the sign-in server lets no client register itself: register an application there and set its id as oauth.client_id of the server")
	}
	if len(at.ClientAuths) > 0 && !slices.Contains(at.ClientAuths, signin.ClientAuthNone) {
		t.ClientAuth = signin.ClientAuthBasic
		if !slices.Contains(at.ClientAuths, signin.ClientAuthBasic) {
			t.ClientAuth = signin.ClientAuthPost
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
	if err := w.Ask(ctx, httpclient.WebRequest{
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
