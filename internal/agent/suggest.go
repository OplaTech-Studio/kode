package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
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
	// A limit on the tokens is what some models refuse, or spend on thinking. An
	// answer that is too long to offer is left where it becomes so.
	answered := 0
	resp, err := l.askBeside(ctx, suggestPrompt, func(ev llm.StreamEvent) error {
		if answered += utf8.RuneCountInString(ev.TextDelta); answered > 2*maxSuggestRunes {
			return errNoSuggestion
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return suggestedText(resp)
}

// askBeside sends the conversation so far and text after it, which does not
// become part of it. In a turn that is every step that is over.
func (l *Loop) askBeside(ctx context.Context, text string, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	client, spec, err := l.resolveModel()
	if err != nil {
		return llm.ChatResponse{}, err
	}
	history := append(l.session.History(), llm.Message{Role: llm.RoleUser, Content: text})
	req := l.chatRequest(l.session.Prefix(), history, spec)
	req.ResponseSchema = nil
	req.HasFallback, req.Patient = true, false // not worth many tries
	resp, err := client.StreamChat(ctx, req, onEvent)
	if resp.HasUsage {
		l.router.RecordUsage(spec, resp.Usage)
	}
	return resp, err
}

const asidePrompt = "[This is kode.] While the work goes on the user asks you something beside it. Answer from this conversation and what you know, in the language of the question and as short as it allows: the answer first, in one sentence, then short paragraphs or a list. " +
	"Call no tool; when you would need one to know, say so. Neither the question nor your answer stays in the conversation, so promise nothing.\n\n"

// Aside answers a question of the user about the conversation without becoming
// part of it, also while a turn is running. The model sees the earlier ones too. said
// gets the answer as it is written.
func (l *Loop) Aside(ctx context.Context, question string, earlier []ui.AsideExchange, said func(text string)) (string, error) {
	var text strings.Builder
	text.WriteString(asidePrompt)
	if len(earlier) > 0 {
		text.WriteString("What the user asked beside the work before, and your answers:\n\n")
		for _, x := range earlier {
			text.WriteString("Question: " + x.Question + "\nAnswer: " + x.Answer + "\n\n")
		}
		text.WriteString("The question now:\n")
	}
	text.WriteString(question)
	resp, err := l.askBeside(ctx, text.String(), func(ev llm.StreamEvent) error {
		if ev.TextDelta != "" {
			said(ev.TextDelta)
		}
		return nil
	})
	answer := strings.TrimSpace(resp.Message.Content)
	switch {
	case err != nil:
		return answer, err
	case answer == "" && len(resp.Message.ToolCalls) > 0:
		return "", errors.New("the model wanted to look something up, and a question beside the work has no tools: ask it as a message")
	case answer == "":
		return "", errors.New("the model gave no answer")
	}
	return answer, nil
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
		text == "", strings.HasPrefix(text, "!"), textutil.IsCommand(text), saysTheQuestion(text),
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
