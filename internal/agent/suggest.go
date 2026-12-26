package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	noSuggestion = "NONE"

	// suggestPrompt asks for the user's next message.
	suggestPrompt = "[This is kode, not the user.] Predict the message the user will most likely send you next, to offer it to them in the input box. " +
		"Answer with that message alone, on one line of at most 12 words, in the user's language and in the way they write: " +
		"what they would ask for now, such as the next step you named, or yes to the question you ended with. " +
		"Call no tool and explain nothing. Answer " + noSuggestion + " when the conversation does not show what comes next."

	maxSuggestRunes = 120
)

var errNoSuggestion = errors.New("the model gave no message to suggest")

// SuggestPrompt asks the model for the message the user will likely send next,
// "" when the model cannot tell. The request is the last one and a question after it, so
// a provider has nearly all of it cached. Nothing of it enters the conversation;
// what it costs counts as the rest does.
func (l *Loop) SuggestPrompt(ctx context.Context) (string, error) {
	client, spec, err := l.resolveModel()
	if err != nil {
		return "", err
	}
	history := append(l.session.History(), llm.Message{Role: llm.RoleUser, Content: suggestPrompt})
	req := l.chatRequest(l.session.Prefix(), history, spec)
	req.ResponseSchema = nil
	req.HasFallback, req.Patient = true, false // not worth many tries
	// A limit on the tokens is what some models refuse, or spend on thinking. An
	// answer that is too long to offer is left where it becomes so.
	answered := 0
	resp, err := client.StreamChat(ctx, req, func(ev llm.StreamEvent) error {
		if answered += utf8.RuneCountInString(ev.TextDelta); answered > 2*maxSuggestRunes {
			return errNoSuggestion
		}
		return nil
	})
	if resp.HasUsage {
		l.router.RecordUsage(spec, resp.Usage)
	}
	if err != nil {
		return "", err
	}
	return suggestedText(resp)
}

// suggestedText is the answer to suggestPrompt, if it can be offered. One key puts
// it into the box and one more sends it, so what a file or a page may have
// talked the model into must not become a shell command ("!") or one of kode's.
func suggestedText(resp llm.ChatResponse) (string, error) {
	text := unquote(strings.TrimSpace(resp.Message.Content))
	switch {
	case strings.EqualFold(strings.Trim(text, ".*"), noSuggestion):
		return "", nil
	case resp.FinishReason == "length", resp.FinishReason == "content_filter", len(resp.Message.ToolCalls) > 0,
		text == "", strings.HasPrefix(text, "!"), strings.HasPrefix(text, "/"), saysTheQuestion(text),
		utf8.RuneCountInString(text) > maxSuggestRunes,
		strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }):
		return "", errNoSuggestion
	}
	return text, nil
}

// saysTheQuestion reports whether text only says suggestPrompt again, as a model
// did with "Predict what the user will ask next.".
func saysTheQuestion(text string) bool {
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) })
	}
	asked, said := words(suggestPrompt), words(text)
	return len(said) > 3 && !slices.ContainsFunc(said, func(w string) bool { return !slices.Contains(asked, w) })
}

// unquote takes off quotes around the whole text, not ones that belong to it.
func unquote(text string) string {
	for _, pair := range []string{`""`, "''", "``", "“”"} {
		quotes := []rune(pair)
		inner, opened := strings.CutPrefix(text, string(quotes[0]))
		inner, closed := strings.CutSuffix(inner, string(quotes[1]))
		if opened && closed && !strings.ContainsAny(inner, pair) {
			return strings.TrimSpace(inner)
		}
	}
	return text
}
