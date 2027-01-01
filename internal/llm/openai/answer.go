package openai

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// deltaText is the text of a delta. Mistral sends a list of chunks while its model thinks, and
// what it thought in a list inside that: https://docs.mistral.ai/capabilities/reasoning.
type deltaText struct{ text, thinking string }

func (d *deltaText) UnmarshalJSON(raw []byte) error {
	if raw[0] != '[' {
		return json.Unmarshal(raw, &d.text)
	}
	var chunks []struct {
		Text     string    `json:"text"`
		Thinking deltaText `json:"thinking"`
	}
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return err
	}
	for _, c := range chunks {
		d.text += c.Text
		d.thinking += c.Thinking.text
	}
	return nil
}

// finishReasons are the words that some providers have for those of OpenAI: Z.ai
// (https://docs.z.ai/api-reference/llm/chat-completion) and Mistral
// (https://docs.mistral.ai/api/endpoint/chat).
var finishReasons = map[string]string{
	"sensitive":                     "content_filter",
	"model_context_window_exceeded": "length",
	"model_length":                  "length",
}

// givenUp are the reasons of an answer that failed at the provider: of Z.ai, of Mistral, of
// Google for a call that it could not read, and of DeepSeek.
var givenUp = map[string]int{
	"network_error":                http.StatusBadGateway,
	"error":                        http.StatusBadGateway,
	"function_call_filter":         http.StatusBadGateway,
	"insufficient_system_resource": http.StatusServiceUnavailable,
}

// finish takes the reason why an answer ended. Google puts its own after that of OpenAI, as in
// "content_filter: RECITATION".
func finish(reply *stream.Reply, reason string) error {
	word, _, _ := strings.Cut(reason, ":")
	if status := givenUp[word]; status != 0 {
		if status == http.StatusBadGateway { // the model has worked on it, which costs its tokens each time
			if err := reply.Grow(len(reason)); err != nil {
				return err
			}
		}
		return reply.Fail(status, []byte("the provider gave up in the middle of the answer: "+reason))
	}
	if known, ok := finishReasons[word]; ok {
		word = known
	}
	reply.FinishReason = word
	return nil
}
