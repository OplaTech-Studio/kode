package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// sentMessage is what the tests look at in a message of a request.
type sentMessage struct {
	Reasoning  *string           `json:"reasoning_content"`
	Details    []json.RawMessage `json:"reasoning_details"`
	ToolCallID string            `json:"tool_call_id"`
	ToolCalls  []struct {
		ID    string          `json:"id"`
		Extra json.RawMessage `json:"extra_content"`
		Call  struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// chatAt asks the provider at base, which answers with the stream, and returns the answer and
// the messages that were sent.
func chatAt(t *testing.T, base, model, answer string, history ...llm.Message) (llm.ChatResponse, []sentMessage) {
	t.Helper()
	var body struct {
		Messages []sentMessage `json:"messages"`
	}
	client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{
		Protocol: config.ProtocolOpenAI, BaseURL: base, APIKey: config.NewSecret("sk-unit-test"),
		HTTPClient: httpclient.New(httpclient.WithTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("the request: %v", err)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
		}))),
	}})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: model, Messages: append([]llm.Message{{Role: llm.RoleUser, Content: "go"}}, history...)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body.Messages[1:]
}

const oneWord = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

// A history with a name or an ID that the provider does not take would be refused with every
// request from then on. OpenAI says "Invalid 'messages[2].tool_calls[0].function.name': string
// does not match pattern" and "string too long. Expected a string with maximum length 40", and
// Mistral "Tool call id must be a-z, A-Z, 0-9, with a length of 9."
func TestCallsOfAnotherModelAreTaken(t *testing.T) {
	t.Parallel()
	const long = "chatcmpl-tool-0123456789abcdef0123456789abcdef" // of vLLM
	history := []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "toolu_01", Name: "multi_tool_use.parallel", Arguments: "{}"}, {ID: long, Name: "đọc tệp", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "toolu_01", Content: "no such tool"},
		{Role: llm.RoleTool, ToolCallID: long, Content: "no such tool"},
	}
	for base, takes := range map[string]*regexp.Regexp{
		"https://api.openai.com/v1": regexp.MustCompile(`^.{1,40}$`),
		"https://api.mistral.ai/v1": regexp.MustCompile(`^[a-zA-Z0-9]{9}$`),
	} {
		_, sent := chatAt(t, base, "m", oneWord, history...)
		name := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
		for i, call := range sent[0].ToolCalls {
			if !name.MatchString(call.Call.Name) || !takes.MatchString(call.ID) || sent[1+i].ToolCallID != call.ID {
				t.Errorf("%s: call %q of %q, answered as %q", base, call.ID, call.Call.Name, sent[1+i].ToolCallID)
			}
		}
		if calls := sent[0].ToolCalls; calls[0].ID == calls[1].ID {
			t.Errorf("%s: two calls have the ID %q", base, calls[0].ID)
		}
	}
	if _, sent := chatAt(t, "https://api.openai.com/v1", "m", oneWord, history...); sent[0].ToolCalls[0].ID != "toolu_01" {
		t.Errorf("an ID that is fine became %q", sent[0].ToolCalls[0].ID)
	}
}

// Kimi refuses a call without reasoning: "thinking is enabled but reasoning_content is missing
// in assistant tool call message". The calls of a model that it takes over from have none.
func TestKimiTakesOverFromAModelWithoutReasoning(t *testing.T) {
	t.Parallel()
	_, sent := chatAt(t, "https://api.moonshot.ai/v1", "kimi-k3", oneWord,
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "a", Name: "glob", Arguments: "{}"}}},
		llm.Message{Role: llm.RoleTool, ToolCallID: "a", Content: "main.go"},
		llm.Message{Role: llm.RoleAssistant, ReasoningContent: "I know", ToolCalls: []llm.ToolCall{{ID: "b", Name: "glob", Arguments: "{}"}}},
		llm.Message{Role: llm.RoleTool, ToolCallID: "b", Content: "main.go"},
		llm.Message{Role: llm.RoleAssistant, Content: "done"},
	)
	if r := sent[0].Reasoning; r == nil || *r == "" { // an empty one counts as missing
		t.Errorf("the call has the reasoning %v", r)
	}
	if r := sent[2].Reasoning; r == nil || *r != "I know" {
		t.Errorf("its own reasoning became %v", r)
	}
	if sent[4].Reasoning != nil {
		t.Errorf("a plain answer has the reasoning %q", *sent[4].Reasoning)
	}
}
