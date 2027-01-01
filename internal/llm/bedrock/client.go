// Package bedrock implements llm.Client over the ConverseStream API of Amazon
// Bedrock, without the AWS SDK.
package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	eventStreamType = "application/vnd.amazon.eventstream"
	jsonType        = "application/json"
	// signingName is that of both hosts, bedrock-runtime and bedrock.
	signingName = "bedrock"
)

// Options configures a Client.
type Options struct {
	stream.Endpoint
	// AWS signs the requests when there is no APIKey, for Region.
	AWS       config.AWSCredentials
	Region    string
	CacheMode llm.CacheMode
	Now       func() time.Time // time.Now when nil
}

// Client speaks ConverseStream, and InvokeModel for embeddings.
type Client struct {
	endpoint  *stream.Endpoint
	aws       config.AWSCredentials // empty when a Bedrock API key is used
	region    string
	cacheMode llm.CacheMode
	now       func() time.Time
}

// NewClient returns a client of the Bedrock endpoint in opts.
func NewClient(opts Options) *Client {
	c := &Client{region: opts.Region, cacheMode: opts.CacheMode, now: opts.Now}
	if c.now == nil {
		c.now = time.Now
	}
	if opts.APIKey.IsEmpty() {
		c.aws = opts.AWS
		// What package stream keeps out of errors and the log: AWS answers a wrong
		// signature with all that should have been signed, the session token included.
		opts.APIKey = opts.AWS.SecretAccessKey
		opts.AlsoSecret = []config.Secret{opts.AWS.AccessKeyID, opts.AWS.SessionToken}
	}
	c.endpoint = stream.New(opts.Endpoint)
	return c
}

// StreamChat streams an assistant turn.
//
// Newer Claude models refuse the reasoning in a history that was changed before
// it, as pruning and compaction do. Such a request is sent once more without any
// reasoning, and the answer is marked so that what is older never goes out
// again. Refusals are worded in several ways, so each one of a request with
// reasoning counts.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	req.Messages = anthropic.ShareThinking(req.Messages, req.Model)
	sentReasoning := false
	ask := func(restart bool) (llm.ChatResponse, error) {
		return c.endpoint.Chat(ctx, req, onEvent,
			func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
				body := c.converse(req)
				sentReasoning = body.hasReasoning()
				return c.post(ctx, req.Model, "converse-stream", eventStreamType, body)
			},
			func(r io.Reader, reply *stream.Reply) error { return readAnswer(r, reply, restart) })
	}
	resp, err := ask(false)
	if api, ok := errors.AsType[*llm.APIError](err); ok && api.StatusCode == http.StatusBadRequest && sentReasoning {
		req.Messages = withoutState(req.Messages)
		resp, err = ask(true)
	}
	return resp, c.explain(err)
}

func (c *Client) post(ctx context.Context, model, action, accept string, body any) (*http.Request, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal %s request: %w", action, err)
	}
	req, err := stream.Post(ctx, c.endpoint.BaseURL+"/model/"+escape(model)+"/"+action, accept, nil, payload)
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", action, err)
	}
	c.authorize(req, payload)
	return req, nil
}

// authorize must come last: the signature covers the headers and has the time
// of this attempt.
func (c *Client) authorize(req *http.Request, payload []byte) {
	if c.aws != (config.AWSCredentials{}) {
		sign(req, payload, c.aws, c.region, signingName, c.now())
	} else if key := c.endpoint.APIKey; !key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+key.Value())
	}
}

// explain adds what the user can do about an error of the credentials.
func (c *Client) explain(err error) error {
	const export = "aws configure export-credentials --format env"
	if errors.Is(err, llm.ErrNoAPIKey) {
		return fmt.Errorf("%w: set %s to a Bedrock API key, or AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and, for temporary credentials, AWS_SESSION_TOKEN, in your environment or ~/.kode/.env. "+
			"kode does not read AWS profiles, SSO sessions or roles itself: %s prints their credentials", llm.ErrNoAPIKey, c.endpoint.APIKeyEnv, export)
	}
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok {
		return err
	}
	if msg := strings.ToLower(api.Message); strings.Contains(msg, "token") && strings.Contains(msg, "expired") {
		return fmt.Errorf("%w. The credentials kode was started with are no longer valid: get new ones (%s prints those of an AWS profile), start kode again and /resume", err, export)
	}
	return err
}
