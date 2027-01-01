package llm_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
	"github.com/OplaTech-Studio/kode/internal/llm/bedrock"
	"github.com/OplaTech-Studio/kode/internal/llm/gemini"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/responses"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// A model calls a tool that it made up, and hears that there is none. With that name in the
// history the providers would refuse every later request of the session: "string does not match
// pattern. Expected a string that matches the pattern '^[a-zA-Z0-9_-]+$'".
func TestAToolThatAModelMadeUpEndsNoSession(t *testing.T) {
	t.Parallel()
	for protocol, newClient := range map[string]func(stream.Endpoint) llm.Client{
		config.ProtocolOpenAI:    func(e stream.Endpoint) llm.Client { return openai.NewClient(openai.Options{Endpoint: e}) },
		config.ProtocolAnthropic: func(e stream.Endpoint) llm.Client { return anthropic.NewClient(e, llm.CacheModeNone) },
		config.ProtocolResponses: func(e stream.Endpoint) llm.Client { return responses.NewClient(responses.Options{Endpoint: e}) },
		config.ProtocolGemini:    func(e stream.Endpoint) llm.Client { return gemini.NewClient(gemini.Options{Endpoint: e}) },
		config.ProtocolBedrock: func(e stream.Endpoint) llm.Client {
			return bedrock.NewClient(bedrock.Options{Endpoint: e, Region: "us-east-1"})
		},
	} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)
			for made, want := range map[string]string{
				"multi_tool_use.parallel": "multi_tool_use_parallel",
				"đọc tệp":                 "__c_t_p",
				strings.Repeat("ở", 100):  strings.Repeat("_", 64),
			} {
				_, _ = newClient(stream.Endpoint{Protocol: protocol, BaseURL: srv.URL, APIKey: config.NewSecret("a-made-up-key")}).StreamChat(t.Context(), llm.ChatRequest{Model: "m", Messages: []llm.Message{
					{Role: llm.RoleUser, Content: "hi"},
					{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c", Name: made, Arguments: "{}"}}},
					{Role: llm.RoleTool, ToolCallID: "c", Content: "no such tool", IsError: true},
				}}, nil)
				if sent := string(body); !strings.Contains(sent, `"name":"`+want) || strings.Contains(sent, made) {
					t.Errorf("%q is sent as %s", made, sent)
				}
			}
		})
	}
}
