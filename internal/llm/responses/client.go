// Package responses implements llm.Client over the OpenAI Responses API. Only
// there do the reasoning models of OpenAI get back what they thought before a
// tool call. The history stays with kode, so nothing is stored at the provider.
package responses

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// Options configures a Client.
type Options struct {
	stream.Endpoint
	// CacheMode llm.CacheModeEphemeralBlocks marks the end of the system prompt
	// as a cache breakpoint, which models before GPT-5.6 do not know.
	CacheMode llm.CacheMode
	// SubscriptionToken, where set, gives the access token of a user who signed
	// in with ChatGPT, in place of APIKey. It is asked for every attempt, since
	// the token lives for a short time only, and once more with the token that
	// the provider refused. The requests then keep to what a ChatGPT plan allows.
	SubscriptionToken func(ctx context.Context, refused string) (config.Secret, error)
}

// Client speaks /responses (streaming SSE). Embeddings and the list of models
// are those of the openai package.
type Client struct {
	*openai.Client
	endpoint          *stream.Endpoint
	cacheMode         llm.CacheMode
	subscriptionToken func(ctx context.Context, refused string) (config.Secret, error)
	// withoutExtras has the models that refused what wantsExtras asks for.
	withoutExtras sync.Map
	// refusedStates has the stateKey of each llm.ProviderState that the provider
	// refused. A saved session still holds it, and would send it every time.
	refusedStates sync.Map
}

// NewClient constructs a Client.
func NewClient(opts Options) *Client {
	return &Client{
		Client:            openai.NewClient(openai.Options{Endpoint: opts.Endpoint}),
		endpoint:          stream.New(opts.Endpoint),
		cacheMode:         opts.CacheMode,
		subscriptionToken: opts.SubscriptionToken,
	}
}

// StreamChat streams an assistant turn. A request that is refused for something
// kode can do without is sent once more without it.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	extras := c.wantsExtras(req.Model)
	resp, err := c.chat(ctx, req, onEvent)
	if extras && refusesExtras(err) {
		c.withoutExtras.Store(req.Model, true)
		resp, err = c.chat(ctx, req, onEvent)
		if refusesExtras(err) { // they were not the reason
			c.withoutExtras.Delete(req.Model)
		}
	}
	// OpenAI refuses the state of another organisation with
	// invalid_encrypted_content, and others word it their own way, so any
	// refusal is worth one more request.
	states := c.sentStates(req)
	if refusal(err) == "" || len(states) == 0 {
		return resp, err
	}
	for _, key := range states {
		c.refusedStates.Store(key, true)
	}
	resp, err = c.chat(ctx, req, onEvent)
	if err != nil { // the state was not the reason
		for _, key := range states {
			c.refusedStates.Delete(key)
		}
	}
	return resp, err
}

func (c *Client) chat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	e, err := c.withToken(ctx, "") // Chat does not start without a key
	if err != nil {
		return llm.ChatResponse{}, err
	}
	resp, err := c.send(ctx, &e, req, onEvent)
	if api, ok := errors.AsType[*llm.APIError](err); ok && api.StatusCode == http.StatusUnauthorized && c.subscriptionToken != nil {
		// The token ended before its time, or the clock of this computer is wrong.
		if e, err = c.withToken(ctx, e.APIKey.Value()); err != nil {
			return llm.ChatResponse{}, err
		}
		resp, err = c.send(ctx, &e, req, onEvent)
	}
	return resp, err
}

func (c *Client) send(ctx context.Context, e *stream.Endpoint, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return e.Chat(ctx, req, onEvent, func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
		attempt, err := c.withToken(ctx, "")
		if err != nil {
			return nil, err
		}
		e.APIKey = attempt.APIKey // which e takes out of the errors
		payload, err := json.Marshal(c.wireRequest(req))
		if err != nil {
			return nil, fmt.Errorf("marshal responses request: %w", err)
		}
		return stream.Post(ctx, e.BaseURL+"/responses", "text/event-stream", bearer(e.APIKey), payload)
	}, decode)
}

// withToken returns a copy of the endpoint with the key that is good now.
// refused is one that is not, or "".
func (c *Client) withToken(ctx context.Context, refused string) (stream.Endpoint, error) {
	e := *c.endpoint
	if c.subscriptionToken == nil {
		return e, nil
	}
	var err error
	e.APIKey, err = c.subscriptionToken(ctx, refused)
	return e, err
}

func bearer(key config.Secret) http.Header {
	if key.IsEmpty() {
		return http.Header{}
	}
	return http.Header{"Authorization": {"Bearer " + key.Value()}}
}

// ListModels lists the models of the provider. A ChatGPT plan has a list of its
// own, in the order to show it in.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	if c.subscriptionToken == nil {
		return c.ListModelsFor(ctx, "responses")
	}
	e, err := c.withToken(ctx, "")
	if err != nil {
		return nil, err
	}
	data, err := e.ListModels(ctx, e.BaseURL+"/models", bearer(e.APIKey))
	if err != nil {
		return nil, err
	}
	var list struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("GET /models: not a model list: %w", err)
	}
	var out []llm.ModelInfo
	for _, m := range list.Models {
		if m.Visibility == "list" && config.CheckModelName(m.Slug) == nil {
			out = append(out, llm.ModelInfo{ID: m.Slug})
		}
	}
	return out, nil
}

// wantsExtras reports whether to ask model for reasoning summaries and for
// encrypted reasoning. A model without reasoning refuses both, and an
// organisation that is not verified gets no summaries.
func (c *Client) wantsExtras(model string) bool {
	_, refused := c.withoutExtras.Load(model)
	return !refused
}

func refusesExtras(err error) bool {
	message, param, _ := llm.ParseAPIErrorBody(refusal(err))
	reason := cmp.Or(param, message)
	return strings.Contains(reason, "summary") || strings.Contains(reason, "include")
}

// refusal is the provider's error body when err says that something in the
// request is wrong, and "" for any other error. A history that is too long and
// one that breaks a policy are not such: they must not be sent again.
func refusal(err error) string {
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok || !slices.Contains([]int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity}, api.StatusCode) {
		return ""
	}
	body := api.Status.Body
	if strings.Contains(body, "context_length_exceeded") || strings.Contains(body, "invalid_prompt") {
		return ""
	}
	return body
}

func stateKey(s *llm.ProviderState) [sha256.Size]byte { return sha256.Sum256(s.Data) }

// sentStates returns the keys of the states that a request for req sends.
func (c *Client) sentStates(req llm.ChatRequest) [][sha256.Size]byte {
	var keys [][sha256.Size]byte
	for _, m := range req.Messages {
		if s := m.State; s != nil && s.Protocol == c.endpoint.Protocol && s.Model == req.Model && len(c.stateItems(s)) > 0 {
			keys = append(keys, stateKey(s))
		}
	}
	return keys
}

// stateItems returns the output items that s holds, none when the provider
// refused them before.
func (c *Client) stateItems(s *llm.ProviderState) []json.RawMessage {
	if s == nil {
		return nil
	}
	if _, refused := c.refusedStates.Load(stateKey(s)); refused {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(s.Data, &items) != nil {
		return nil // a damaged session file: the message is sent without it
	}
	return items
}
