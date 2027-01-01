// Package anthropic implements llm.Client over the Messages API of Anthropic,
// without its SDK.
package anthropic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

// apiVersion is the current one. It takes no temperature, with any model.
const apiVersion = "2026-10-21"

// Client speaks /v1/messages (streaming SSE) and /v1/models.
type Client struct {
	endpoint  *stream.Endpoint
	cacheMode llm.CacheMode
}

// NewClient returns a client of the endpoint, whose base URL may be that of a
// gateway, with a path, and with or without the /v1 at its end.
func NewClient(e stream.Endpoint, cacheMode llm.CacheMode) *Client {
	c := &Client{endpoint: stream.New(e), cacheMode: cacheMode}
	c.endpoint.BaseURL = strings.TrimSuffix(c.endpoint.BaseURL, "/v1")
	return c
}

func (c *Client) header() http.Header {
	h := http.Header{"Anthropic-Version": {apiVersion}}
	if key := c.endpoint.APIKey; !key.IsEmpty() {
		h.Set("X-Api-Key", key.Value())
	}
	return h
}

// StreamChat streams an assistant turn over SSE, which must end with
// message_stop or at least come to the reason why the model stopped. A request that is refused with thinking of earlier answers in
// it is sent once more without: the API refuses such blocks for reasons kode
// cannot see, and the same history would be refused for ever.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	req.Messages = ShareThinking(req.Messages, req.Model)
	resp, sent, err := c.ask(ctx, req, onEvent, true)
	if api, ok := errors.AsType[*llm.APIError](err); ok && api.StatusCode == http.StatusBadRequest && !sent.Bare {
		resp, _, err = c.ask(ctx, req, onEvent, false)
	}
	return resp, err
}

// ask sends the request, with the thinking of earlier answers if it may, and
// returns what the answer has to remember of it.
func (c *Client) ask(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error, withThinking bool) (llm.ChatResponse, sentPrefix, error) {
	var sent sentPrefix
	resp, err := c.endpoint.Chat(ctx, req, onEvent,
		func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
			payload, prefix, err := c.encodeRequest(req, withThinking)
			if err != nil {
				return nil, fmt.Errorf("marshal messages request: %w", err)
			}
			sent = prefix
			return stream.Post(ctx, c.endpoint.BaseURL+"/v1/messages", "text/event-stream", c.header(), payload)
		},
		func(body io.Reader, reply *stream.Reply) error {
			return (&answer{log: logging.FromContext(ctx), reply: reply, sent: sent}).read(body)
		})
	return resp, sent, err
}

// Embed fails: Anthropic has no embeddings.
func (c *Client) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, errors.New("the anthropic protocol has no embeddings; set models.embedding to a model of another provider")
}
