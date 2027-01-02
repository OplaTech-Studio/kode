package gemini

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

type embedRequest struct {
	Model   string  `json:"model,omitempty"`
	Content content `json:"content"`
}

type embedding struct {
	Values     []float32 `json:"values"`
	Statistics struct {
		TokenCount float64 `json:"token_count"`
	} `json:"statistics"`
}

// embedResponse is the answer of any of the three embedding calls.
type embedResponse struct {
	Embeddings  []embedding `json:"embeddings"` // batchEmbedContents
	Embedding   *embedding  `json:"embedding"`  // embedContent
	Predictions []struct {  // predict
		Embeddings embedding `json:"embeddings"`
	} `json:"predictions"`
	Usage usage `json:"usageMetadata"`
}

// Embed returns one vector for each input.
func (c *Client) Embed(ctx context.Context, model string, inputs []string) (vectors [][]float32, err error) {
	vectors, _, err = c.EmbedWithUsage(ctx, model, inputs)
	return vectors, err
}

// EmbedWithUsage is Embed that also returns the tokens it took, with an error
// too: those of the requests before it.
func (c *Client) EmbedWithUsage(ctx context.Context, model string, inputs []string) (vectors [][]float32, spent llm.TokenUsage, err error) {
	if len(inputs) == 0 {
		return nil, spent, nil
	}
	signed, err := c.signedIn(ctx)
	if err != nil {
		return nil, spent, err
	}
	size := len(inputs)
	if c.isVertex() {
		// ponytail: one text a request is all that gemini-embedding takes here.
		// Send some at a time if indexing gets slow.
		size = 1
	}
	for batch := range slices.Chunk(inputs, size) {
		got, tokens, err := c.embedBatch(ctx, signed, model, batch)
		spent.InputTokens += tokens
		if err != nil {
			return nil, spent, err
		}
		vectors = append(vectors, got...)
	}
	return vectors, spent, nil
}

func (c *Client) embedBatch(ctx context.Context, signed *Client, model string, inputs []string) (vectors [][]float32, tokens int, err error) {
	method, body := c.embedCall(model, inputs)
	var resp embedResponse
	if err := signed.endpoint.Embed(ctx, model, &resp, func(ctx context.Context) (*http.Request, error) {
		if err := c.renew(ctx, signed); err != nil {
			return nil, err
		}
		return signed.post(ctx, model, method, "application/json", body)
	}); err != nil {
		return nil, 0, err
	}
	found := resp.Embeddings
	if resp.Embedding != nil {
		found = append(found, *resp.Embedding)
	}
	for _, p := range resp.Predictions {
		found = append(found, p.Embeddings)
	}
	tokens = resp.Usage.tokens().InputTokens
	for _, e := range found {
		if len(e.Values) == 0 {
			return nil, tokens, fmt.Errorf("%s answered with an empty embedding", method)
		}
		tokens += int(max(0, e.Statistics.TokenCount))
		vectors = append(vectors, e.Values)
	}
	if len(vectors) != len(inputs) {
		return nil, tokens, fmt.Errorf("%s answered with %d embeddings for %d texts", method, len(vectors), len(inputs))
	}
	return vectors, tokens, nil
}

// embedCall is the call that embeds inputs, and its body. On Vertex AI there is
// one input; text-embedding-* and gemini-embedding-001 use predict, while newer
// Gemini embedding models (gemini-embedding-2+) use embedContent.
func (c *Client) embedCall(model string, inputs []string) (method string, body any) {
	text := func(s string) content { return content{Parts: []any{part{Text: s}}} }
	switch {
	case !c.isVertex():
		requests := make([]embedRequest, len(inputs))
		for i, input := range inputs {
			requests[i] = embedRequest{Model: "models/" + model, Content: text(input)}
		}
		return "batchEmbedContents", map[string]any{"requests": requests}
	case strings.HasPrefix(model, "gemini-") && !strings.HasPrefix(model, "gemini-embedding-001") && !strings.HasPrefix(model, "gemini-embedding-exp"):
		return "embedContent", embedRequest{Content: text(inputs[0])}
	}
	return "predict", map[string]any{"instances": []map[string]string{{"content": inputs[0]}}}
}
