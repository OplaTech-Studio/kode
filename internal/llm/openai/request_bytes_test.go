package openai_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

// A provider caches a prompt by its exact bytes, so a request may not change
// by accident: the file holds what each option sends, headers included.
func TestRequestBytes(t *testing.T) {
	t.Parallel()
	temperature := 0.2
	full := llm.ChatRequest{
		Model: "qwen/model-1",
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You are <kode> & friends."},
			{Role: llm.RoleUser, Content: "look [Image #1]", Images: []llm.Image{{MediaType: "image/png", Data: []byte("\x89PNG")}}},
			{
				Role: llm.RoleAssistant, ReasoningContent: "let me see",
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "read_file", Arguments: `{"path":"a.go"}`},
					{ID: "c2", Name: "glob", Arguments: `{"pattern":`},
				},
			},
			{Role: llm.RoleTool, ToolCallID: "c1", Content: "package a"},
			{Role: llm.RoleTool, ToolCallID: "c2", IsError: true},
			{
				Role: llm.RoleAssistant, Content: "Xin chào", ReasoningContent: "done",
				State: &llm.ProviderState{Model: "qwen/model-1", Data: []byte(`{"secret":"state"}`)},
			},
			{Role: llm.RoleUser, Content: "next"},
		},
		Tools: []llm.ToolSpec{
			{Name: "glob", Description: "Find files"},
			{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		},
	}
	tuned := llm.ChatRequest{
		Model:           "m",
		Messages:        []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Temperature:     &temperature,
		MaxTokens:       64,
		ReasoningEffort: "high",
		ResponseSchema:  json.RawMessage(`{"type":"object"}`),
	}

	var got strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(&got, "%s %s\nAccept: %s\nAuthorization: %s\nContent-Type: %s\n%s\n\n",
			r.Method, r.URL, r.Header.Get("Accept"), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body)
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, okStream)
	}))
	t.Cleanup(srv.Close)

	key := config.NewSecret("sk-unit-test")
	for _, tc := range []struct {
		name string
		opts openai.Options
		req  llm.ChatRequest
	}{
		{"plain", openai.Options{BaseURL: srv.URL + "/v1", APIKey: key}, full},
		{"no key", openai.Options{BaseURL: srv.URL + "/v1/"}, tuned},
		{"cache hints", openai.Options{BaseURL: srv.URL + "/v1", APIKey: key, CacheMode: llm.CacheModeEphemeralBlocks}, full},
		{"reasoning", openai.Options{BaseURL: srv.URL + "/v1", APIKey: key, SendReasoning: "always"}, full},
	} {
		_, _ = fmt.Fprintf(&got, "# %s\n", tc.name)
		if _, err := openai.NewClient(tc.opts).StreamChat(context.Background(), tc.req, nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	_, _ = got.WriteString("# embeddings\n")
	client := openai.NewClient(openai.Options{BaseURL: srv.URL + "/v1", APIKey: key})
	if _, err := client.Embed(context.Background(), "embed-1", []string{"a <b>", "c"}); err != nil {
		t.Fatalf("embeddings: %v", err)
	}

	want, err := os.ReadFile("testdata/requests.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("the requests changed; got:\n%s", got.String())
	}
}
