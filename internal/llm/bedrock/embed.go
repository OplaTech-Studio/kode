package bedrock

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// cohere3MaxBytes is the most characters that Cohere Embed 3 takes in a text.
const cohere3MaxBytes = 2048

// Embed returns a vector for each input.
func (c *Client) Embed(ctx context.Context, model string, inputs []string) ([][]float32, error) {
	vecs, _, err := c.EmbedWithUsage(ctx, model, inputs)
	return vecs, err
}

// EmbedWithUsage is Embed that also returns the tokens, which only Titan counts.
// Each family has a body of its own.
func (c *Client) EmbedWithUsage(ctx context.Context, model string, inputs []string) ([][]float32, llm.TokenUsage, error) {
	var usage llm.TokenUsage
	vecs := make([][]float32, 0, len(inputs))
	switch {
	case len(inputs) == 0:
	case strings.Contains(model, "amazon.titan-embed-text"):
		for _, text := range inputs { // one text per request is all it takes
			var out struct {
				Embedding []float32 `json:"embedding"`
				Tokens    int       `json:"inputTextTokenCount"`
			}
			if err := c.invoke(ctx, model, map[string]string{"inputText": text}, &out); err != nil {
				return nil, usage, err
			}
			vecs = append(vecs, out.Embedding)
			usage.InputTokens += out.Tokens
		}
	case strings.Contains(model, "cohere.embed"):
		texts := make([]string, len(inputs))
		for i, text := range inputs {
			texts[i] = text
			if !strings.Contains(model, "embed-v4") {
				texts[i] = textutil.TruncateUTF8(text, cohere3MaxBytes)
			}
		}
		var out struct {
			Embeddings [][]float32 `json:"embeddings"`
		}
		if err := c.invoke(ctx, model, map[string]any{"input_type": "search_document", "texts": texts}, &out); err != nil {
			return nil, usage, err
		}
		vecs = out.Embeddings
	default:
		return nil, usage, fmt.Errorf("on Bedrock kode makes embeddings with the text models of Titan and Cohere, not with %s", model)
	}
	if len(vecs) != len(inputs) {
		return nil, usage, fmt.Errorf("embeddings count mismatch: got %d, want %d", len(vecs), len(inputs))
	}
	return vecs, usage, nil
}

func (c *Client) invoke(ctx context.Context, model string, body, out any) error {
	return c.explain(c.endpoint.Embed(ctx, model, out, func(ctx context.Context) (*http.Request, error) {
		return c.post(ctx, model, "invoke", jsonType, body)
	}))
}
