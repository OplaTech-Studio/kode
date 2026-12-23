package openai_test

import (
	"context"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

// Some OpenAI-compatible endpoints send every parallel call as one complete
// delta without an index (or with index 0) and with its own id.
func TestParallelCallsSharingOneIndexStaySeparate(t *testing.T) {
	t.Parallel()
	srv, _ := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"id":"a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"b","type":"function","function":{"name":"glob","arguments":"{\"pattern\":\"*.go\"}"}}]},"finish_reason":"tool_calls"}]}`)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKey: config.NewSecret("k")})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("two calls with ids a and b became %+v", resp.Message.ToolCalls)
	}
}

// Proxies that give one call a new id in every delta must not split it.
func TestCallWithChangingIDsStaysOne(t *testing.T) {
	t.Parallel()
	srv, _ := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"read_file","arguments":"\"a.go\"}"}}]},"finish_reason":"tool_calls"}]}`)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKey: config.NewSecret("k")})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls := resp.Message.ToolCalls; len(calls) != 1 || calls[0].Arguments != `{"path":"a.go"}` {
		t.Fatalf("one call became %+v", calls)
	}
}
