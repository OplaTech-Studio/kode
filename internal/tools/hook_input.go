package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// redactionMarker replaces a secret in what a hook sees.
const redactionMarker = "[REDACTED]"

var hookURLUserInfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/"'<>@]+)@`)

func (h *hookExecutor) scrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	for _, secret := range h.secretLiterals() {
		s = strings.ReplaceAll(s, secret, redactionMarker)
	}
	return hookURLUserInfoRe.ReplaceAllString(s, "${1}"+redactionMarker+"@")
}

// scrubJSON returns raw with the secrets in its strings, keys and numbers
// redacted, and whether there were any. It judges decoded values, because in
// raw JSON a newline is two characters and an escape can hide part of a secret.
// Every byte outside a redacted value is kept, so input without a secret is
// returned as it is.
func (h *hookExecutor) scrubJSON(raw json.RawMessage) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	copied := 0
	for {
		from := dec.InputOffset()
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return json.RawMessage(h.scrubSecrets(string(raw))), true
		}
		var text string
		switch v := token.(type) {
		case string:
			text = v
		case json.Number:
			text = v.String()
		default:
			continue
		}
		clean := h.scrubSecrets(text)
		if clean == text {
			continue
		}
		end := int(dec.InputOffset())
		start := end - len(bytes.TrimLeft(raw[from:end], " \t\r\n,:"))
		out.Write(raw[copied:start])
		if err := enc.Encode(clean); err != nil {
			return json.RawMessage(`{}`), true
		}
		out.Truncate(out.Len() - 1) // the newline Encode appends
		copied = end
	}
	if copied == 0 {
		return raw, false
	}
	out.Write(raw[copied:])
	return out.Bytes(), true
}

// PreToolUse runs the matching hooks on a redacted copy of input. It refuses an
// updated_input that carries the redaction marker back, which would make kode
// write the marker where the model sent the real text.
func (h *hookExecutor) PreToolUse(ctx context.Context, agentName, toolName, callID string, input json.RawMessage) (agent.HookDecision, error) {
	redacted := false
	dec, err := h.runEventWithMutableInput(ctx, config.HookPreToolUse, toolName, true, normalizeJSONObjectOrEmpty(input), func(cur json.RawMessage) hookStdinPayload {
		clean, found := h.scrubJSON(cur)
		redacted = redacted || found
		return hookStdinPayload{
			HookEventName: string(config.HookPreToolUse),
			SessionID:     h.currentSessionID(),
			CWD:           h.currentCWD(),
			AgentName:     h.capAndScrubField(agentName),
			ToolName:      h.capAndScrubField(toolName),
			ToolCallID:    h.capAndScrubField(callID),
			ToolInput:     clean,
		}
	})
	if err == nil && redacted && bytes.Contains(dec.UpdatedInput, []byte(redactionMarker)) {
		return h.failClosedPreToolUse("updated_input", "it carries "+redactionMarker+" where kode hid a secret from the hook; running it would write the marker instead of the real text"), nil
	}
	return dec, err
}
