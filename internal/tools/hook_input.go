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
// model sent: an argument that is repeated or in another letter case, which a
// hook and the tool may read differently, and an updated_input that carries the
// redaction marker back.
func (h *hookExecutor) PreToolUse(ctx context.Context, agentName, toolName, callID string, input json.RawMessage) (agent.HookDecision, error) {
	if inHookExecution(ctx) || !h.hasMatchingEventHooks(ctx, config.HookPreToolUse, toolName) {
		return agent.HookDecision{}, nil
	}
	if msg := ambiguousArgument(toolName, input); msg != "" {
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
	if msg := ambiguousArgument(toolName, dec.UpdatedInput); msg != "" {
		return h.failClosedPreToolUse("updated_input", msg), nil
	}
	if redacted && carriesMarker(dec.UpdatedInput) {
		return h.failClosedPreToolUse("updated_input", "it carries "+redactionMarker+" where kode hid a secret from the hook; running it would write the marker instead of the real text"), nil
	}
	return dec, nil
}

// ambiguousArgument describes a top-level argument that a hook and the tool may
// read differently. A name given twice is one: a hook's JSON reader takes the
// last value, while encoding/json keeps an earlier one over a null. So is a
// built-in tool's name that is not lower-case ASCII, as every built-in argument
// name is: encoding/json also accepts upper case and letters such as the long
// s, the last one winning. MCP servers get the raw arguments and name them as
// they like, so only a repeat is refused for their tools. And what an answer of a
// hook begins a new input with is refused for all: a guard that prints the input it
// looks at, and nothing else, would answer with it.
func ambiguousArgument(toolName string, input json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(input))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return ""
	}
	builtIn := !strings.HasPrefix(toolName, "mcp__")
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || dec.Decode(new(json.RawMessage)) != nil {
			return ""
		}
		if seen[name] {
			return fmt.Sprintf("%s: argument %q is given twice", toolName, ui.ClipOneLine(name, 64))
		}
		seen[name] = true
		if strings.EqualFold(name, "updated_input") || strings.EqualFold(name, "hookSpecificOutput") {
			return fmt.Sprintf("%s: argument %q is what a hook answers with, and no argument of a call", toolName, name)
		}
		if builtIn && strings.ContainsFunc(name, func(r rune) bool { return r >= utf8.RuneSelf || unicode.IsUpper(r) }) {
			return fmt.Sprintf("%s: unknown argument %q; argument names are lower case", toolName, ui.ClipOneLine(name, 64))
		}
	}
	return ""
}
