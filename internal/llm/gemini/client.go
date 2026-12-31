// Package gemini implements llm.Client over Google's generateContent API, on
// the Gemini API and on Vertex AI.
package gemini

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// maxModelPages ends a list of models whose pages never do. Google lists all
// it has on the first.
const maxModelPages = 10

// Options configures a Client.
type Options struct {
	// Endpoint has config.ProtocolGemini or config.ProtocolVertex. For Vertex
	// AI its APIKey is the content of a credentials file.
	stream.Endpoint
	// Project and Location are those of Vertex AI.
	Project, Location string
}

// Client speaks generateContent and the embedding calls next to it.
type Client struct {
	endpoint *stream.Endpoint
	models   string       // the URL of the models
	tokens   *tokenSource // nil where the key itself is sent
	// quotaProject goes with the token of a login: Google's libraries send it,
	// and some services refuse a login without one.
	quotaProject string
	unused       bool // no request was made with the token yet
}

// NewClient constructs a Client.
func NewClient(opts Options) *Client {
	e := stream.New(opts.Endpoint)
	if e.Protocol != config.ProtocolVertex {
		// The URL that Google shows ends in the version.
		return &Client{endpoint: e, models: strings.TrimSuffix(e.BaseURL, "/v1beta") + "/v1beta/models"}
	}
	c := &Client{endpoint: e, models: strings.TrimSuffix(e.BaseURL, "/v1") + "/v1/projects/" + url.PathEscape(opts.Project) +
		"/locations/" + url.PathEscape(opts.Location) + "/publishers/google/models"}
	if !e.APIKey.IsEmpty() || !config.IsLoopbackURL(e.BaseURL) {
		c.tokens = &tokenSource{credentials: e.APIKey, client: e.HTTPClient}
	}
	return c
}

func (c *Client) isVertex() bool { return c.endpoint.Protocol == config.ProtocolVertex }

// signedIn is c with the token of Vertex AI for its key, so that the endpoint
// keeps the token out of errors and the log as it does with a key.
func (c *Client) signedIn(ctx context.Context) (*Client, error) {
	if c.tokens == nil {
		return c, nil
	}
	token, quotaProject, err := c.tokens.get(ctx)
	if err != nil {
		return nil, err
	}
	e := *c.endpoint
	e.APIKey = token
	return &Client{endpoint: &e, models: c.models, quotaProject: quotaProject, unused: true}, nil
}

// renew gives signed, which came from signedIn, the token that is good now, unless this is the
// first request with it. The wait before another try can be longer than a token lasts.
func (c *Client) renew(ctx context.Context, signed *Client) error {
	if c.tokens == nil || signed.unused {
		signed.unused = false
		return nil
	}
	now, err := c.signedIn(ctx)
	if err != nil {
		return err
	}
	signed.endpoint.APIKey, signed.quotaProject = now.endpoint.APIKey, now.quotaProject
	return nil
}

func (c *Client) header() http.Header {
	key := c.endpoint.APIKey.Value()
	switch {
	case key == "":
		return nil
	case c.quotaProject != "":
		return http.Header{"Authorization": {"Bearer " + key}, "X-Goog-User-Project": {c.quotaProject}}
	case c.isVertex():
		return http.Header{"Authorization": {"Bearer " + key}}
	}
	return http.Header{"X-Goog-Api-Key": {key}}
}

// post makes the request that calls method, such as predict, of model.
func (c *Client) post(ctx context.Context, model, method, accept string, body any) (*http.Request, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal %s request: %w", method, err)
	}
	return stream.Post(ctx, c.models+"/"+url.PathEscape(model)+":"+method, accept, c.header(), payload)
}

// StreamChat streams an assistant turn over SSE, which ends with the reason
// why the model stopped.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	signed, err := c.signedIn(ctx) // Chat does not start without a key
	if err != nil {
		return llm.ChatResponse{}, err
	}
	return signed.endpoint.Chat(ctx, req, onEvent, func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
		if err := c.renew(ctx, signed); err != nil {
			return nil, err
		}
		return signed.chatRequest(ctx, req)
	}, decodeChat)
}

// ListModels lists the models that can chat.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	if c.isVertex() {
		return nil, errors.New("models are not listed by Vertex AI; give the name of one, such as gemini-3.8-flash")
	}
	var out []llm.ModelInfo
	query := url.Values{"pageSize": {"1000"}}
	for range maxModelPages {
		data, err := c.endpoint.ListModels(ctx, c.models+"?"+query.Encode(), c.header())
		if err != nil {
			return nil, err
		}
		var page struct {
			Models        []modelInfo `json:"models"`
			NextPageToken string      `json:"nextPageToken"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("GET /models: not a model list: %w", err)
		}
		for _, m := range page.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if config.CheckModelName(id) != nil || !slices.Contains(m.Methods, "generateContent") {
				continue
			}
			info := llm.ModelInfo{ID: id, ContextWindow: max(0, m.InputTokenLimit)}
			if m.Thinking {
				info.Efforts = []string{"low", "medium", "high"} // not every model takes minimal
			}
			out = append(out, info)
		}
		if page.NextPageToken == "" {
			break
		}
		query.Set("pageToken", page.NextPageToken)
	}
	slices.SortFunc(out, func(a, b llm.ModelInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

type modelInfo struct {
	Name            string   `json:"name"`
	InputTokenLimit int      `json:"inputTokenLimit"`
	Methods         []string `json:"supportedGenerationMethods"`
	Thinking        bool     `json:"thinking"`
}
