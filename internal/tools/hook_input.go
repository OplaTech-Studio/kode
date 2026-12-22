package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// redactionMarker replaces a secret in what a hook sees.
const (
	redactionWord   = "REDACTED"
	redactionMarker = "[" + redactionWord + "]"
)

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

// carriesMarker reports whether a string of raw holds the marker. It looks for
// the bare word in the decoded strings, because a hook may hand the marker back
// with its brackets quoted for a shell or escaped for JSON.
func carriesMarker(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := dec.Token()
		if err != nil {
			return false
		}
		if s, ok := token.(string); ok && strings.Contains(s, redactionWord) {
			return true
		}
	}
}

// PreToolUse runs the matching hooks on a redacted copy of input. It refuses
// what would make kode run something other than what the hooks judged or the
// model sent: an argument name in another letter case, which the tools decode
// but a hook reading the exact name misses, and an updated_input that carries
// the redaction marker back.
func (h *hookExecutor) PreToolUse(ctx context.Context, agentName, toolName, callID string, input json.RawMessage) (agent.HookDecision, error) {
	if inHookExecution(ctx) || !h.hasMatchingEventHooks(config.HookPreToolUse, toolName) {
		return agent.HookDecision{}, nil
	}
	if msg := misspelledArgument(toolName, input); msg != "" {
		return agent.HookDecision{Blocked: true, Summary: msg, Reason: msg}, nil
	}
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
	if err != nil || len(dec.UpdatedInput) == 0 {
		return dec, err
	}
	if msg := misspelledArgument(toolName, dec.UpdatedInput); msg != "" {
		return h.failClosedPreToolUse("updated_input", msg), nil
	}
	if redacted && carriesMarker(dec.UpdatedInput) {
		return h.failClosedPreToolUse("updated_input", "it carries "+redactionMarker+" where kode hid a secret from the hook; running it would write the marker instead of the real text"), nil
	}
	return dec, nil
}

// misspelledArgument describes a top-level argument of a built-in tool that is
// not lower-case ASCII, as every built-in argument name is. encoding/json also
// accepts upper case and letters such as the long s, the last one winning. MCP
// servers get the raw arguments, so their tools are not checked.
func misspelledArgument(toolName string, input json.RawMessage) string {
	var given map[string]json.RawMessage
	if strings.HasPrefix(toolName, "mcp__") || json.Unmarshal(input, &given) != nil {
		return ""
	}
	for name := range given {
		if strings.ContainsFunc(name, func(r rune) bool { return r >= utf8.RuneSelf || unicode.IsUpper(r) }) {
			return fmt.Sprintf("%s: unknown argument %q; argument names are lower case", toolName, ui.ClipOneLine(name, 64))
		}
	}
	return ""
}
