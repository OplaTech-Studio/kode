package stream

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Not every protocol has a word for not reasoning at all.
func TestNoReasoningIsTheLeastWhereItCannotBeOff(t *testing.T) {
	t.Parallel()
	for protocol, want := range map[string]string{config.ProtocolDeepSeek: "none", config.ProtocolOpenAI: "none", config.ProtocolAnthropic: "minimal", config.ProtocolGemini: "minimal", config.ProtocolBedrock: "minimal"} {
		e := Endpoint{Protocol: protocol, BaseURL: "http://127.0.0.1:1", APIKey: config.NewSecret("k"), HTTPClient: httpclient.New()}
		got := ""
		_, _ = e.Chat(t.Context(), llm.ChatRequest{Model: "m", ReasoningEffort: "none"}, nil, func(_ context.Context, req llm.ChatRequest) (*http.Request, error) {
			got = req.ReasoningEffort
			return nil, errors.New("far enough")
		}, nil)
		if got != want {
			t.Errorf("%s: none is asked as %q, want %q", protocol, got, want)
		}
	}
}
