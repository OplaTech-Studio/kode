package signin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

const (
	chatGPTAuthorizeURL = "https://auth.openai.com/api/accounts/authorize"
	chatGPTTokenURL     = "https://auth.openai.com/api/accounts/oauth/token"
	chatGPTMetadataURL  = "https://auth.openai.com/.well-known/openid-configuration"
	// chatGPTNewClient signs in where kode has no client id for the account yet;
	// the answer brings one.
	chatGPTNewClient = "dynamic_agent_client"
	// chatGPTUse is the permission to use the plan, which the user can refuse.
	chatGPTUse = "chatgpt.tokens.use.direct"
	// Kode has no use for the name and the email address, so it does not ask.
	chatGPTScope = "openid offline_access resource.invoke " + chatGPTUse
)

// ChatGPT is the sign-in with ChatGPT, with which requests to the OpenAI API
// count on the user's plan. OpenAI offers it to open-source tools that run on
// the user's computer: developers.openai.com/siwc/token-sharing-open-source
type ChatGPT struct {
	web   Web
	store Store
	// clientPath has what outlives the tokens: the id of this installation and
	// the client id that OpenAI issued to it for the user's account.
	clientPath string
}

// NewChatGPT keeps the sign-in in home, the directory of kode.
func NewChatGPT(home string, transport httpclient.WebOptions) *ChatGPT {
	transport.Timeout, transport.MaxBodyBytes, transport.NoRedirects = 20*time.Second, 1<<20, true
	c := &ChatGPT{
		web:        Web{Client: httpclient.NewWebClient(transport), UserAgent: "kode"},
		clientPath: filepath.Join(home, "chatgpt-client.yaml"),
	}
	c.store = Store{
		Path: filepath.Join(home, "chatgpt.yaml"),
		Web:  func(context.Context) (Web, error) { return c.web, nil },
		Saw:  func(config.SignIn) { /* kode keeps nothing of the sign-ins it sees */ },
	}
	return c
}

// Token returns the access token to send now. refused is one that OpenAI did not
// take, or "".
func (c *ChatGPT) Token(ctx context.Context, refused string) (config.Secret, error) {
	token, ok, err := c.store.Token(refused)
	if err == nil && !ok {
		// Ctrl+C waits for a renewal under way: a refresh token works only once,
		// and the answer has the next one.
		token, err = c.store.Renew(ctx, refused)
	}
	if err != nil {
		return config.Secret{}, fmt.Errorf("sign-in with ChatGPT: %w", err)
	}
	if token == "" {
		return config.Secret{}, errors.New("not signed in with ChatGPT; /provider signs you in")
	}
	return config.NewSecret(token), nil
}

// SignedIn reports whether there is a sign-in, which may have ended meanwhile.
func (c *ChatGPT) SignedIn() bool {
	token, _, _ := c.store.Token("")
	return token != ""
}

// replaceClient saves the client id for the next sign-in. It returns the one
// before, and the id of this installation, which OpenAI sees only once it is saved.
func (c *ChatGPT) replaceClient(id string) (config.SignIn, error) {
	unlock, err := config.LockFile(c.clientPath)
	if err != nil {
		return config.SignIn{}, err
	}
	defer unlock()
	t, err := config.LoadSignIn(c.clientPath, "")
	if err != nil {
		return t, err
	}
	if t.HostID == "" {
		t.HostID = "urn:uuid:" + uuid.NewV4().String()
	}
	next := t
	next.ClientID = id
	return t, config.SaveSignIn(c.clientPath, next)
}

// SignIn takes the user to the sign-in page, which open shows.
func (c *ChatGPT) SignIn(ctx context.Context, open func(context.Context, string)) error {
	// Saved again once it has worked: OpenAI may have forgotten it, and then the
	// next try needs a new one.
	client, err := c.replaceClient("")
	if err != nil {
		return err
	}
	attempt, answer, err := Visit(ctx, 0, func(a Attempt) (string, error) {
		more := map[string]string{"scope": chatGPTScope, "resource": config.OpenAIBaseURL, "nonce": rand.Text(), "ext_agent_host_id": client.HostID}
		id := client.ClientID
		if id == "" {
			id, more["agent_name_hint"] = chatGPTNewClient, "kode"
		}
		return a.Page(chatGPTAuthorizeURL, id, more)
	}, open)
	if err != nil {
		return err
	}
	code, err := Code(answer)
	if err != nil {
		return err
	}
	issued := answer.Get("client_id")
	switch {
	case client.ClientID == "" && issued == "":
		return errors.New("the sign-in page answers without a client id")
	case client.ClientID == "":
		client.ClientID = issued
	case issued != "" && issued != client.ClientID:
		return errors.New("the sign-in page answers for another client than the one that asked")
	}
	t, err := c.web.Redeem(ctx, config.SignIn{
		TokenURL: chatGPTTokenURL, Resource: config.OpenAIBaseURL, Scope: chatGPTScope, ClientID: client.ClientID,
	}, attempt, code)
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(t.Scope), chatGPTUse) {
		return errors.New("the sign-in does not allow the use of your ChatGPT plan")
	}
	if _, err := c.replaceClient(client.ClientID); err != nil {
		return err
	}
	unlock, err := lockFile(ctx, c.store.Path)
	if err != nil {
		return err
	}
	defer unlock()
	return config.SaveSignIn(c.store.Path, t)
}

// SignOut deletes the sign-in and tells OpenAI so. The next one may be with
// another account, for which the client id does not count.
func (c *ChatGPT) SignOut(ctx context.Context) error {
	t, _, err := Forget(c.store.Path)
	if err != nil {
		return err
	}
	if !t.RefreshToken.IsEmpty() {
		if err = c.revoke(ctx, t); err != nil {
			err = fmt.Errorf("OpenAI may not know: %w", err)
		}
	}
	_, clientErr := c.replaceClient("")
	if err = errors.Join(err, clientErr); err != nil {
		// Without the cause as such: it would pass for a command that did nothing
		// when the user interrupted it.
		return errors.New("signed out on this computer, but " + err.Error())
	}
	return nil
}

func (c *ChatGPT) revoke(ctx context.Context, t config.SignIn) error {
	var at struct {
		Revoke string `json:"revocation_endpoint"`
	}
	if err := c.web.Ask(ctx, httpclient.WebRequest{URL: chatGPTMetadataURL}, &at); err != nil {
		return err
	}
	return c.web.post(ctx, at.Revoke, url.Values{
		"token": {t.RefreshToken.Value()}, "token_type_hint": {"refresh_token"}, "client_id": {t.ClientID},
	}, nil, nil)
}
