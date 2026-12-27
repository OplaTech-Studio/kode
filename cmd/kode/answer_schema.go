package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// schemaMismatchNote starts the notice of a turn whose answer never matched
// --json-schema.
const schemaMismatchNote = "the answer does not match --json-schema: "

// answerSchema is the JSON Schema a -p answer must match.
type answerSchema struct {
	raw      json.RawMessage
	resolved *jsonschema.Resolved
	// clean redacts a string of the answer before the answer is checked, so
	// what is printed is what matched; nil prints it as it is.
	clean func(string) string
}

var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// parseAnswerSchema reads the value of --json-schema. A $ref may only point
// inside the schema, so nothing is fetched.
func parseAnswerSchema(text string) (*answerSchema, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(text)); err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	if !strings.HasPrefix(compact.String(), "{") {
		return nil, errors.New("want a JSON object")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(compact.Bytes(), &schema); err != nil {
		return nil, err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, err
	}
	// The library checks the draft only while it validates.
	draft, err := (&jsonschema.Schema{Schema: schema.Schema}).Resolve(nil)
	if err == nil {
		err = draft.Validate(nil)
	}
	if err != nil {
		return nil, err
	}
	return &answerSchema{raw: compact.Bytes(), resolved: resolved}, nil
}

// extract returns the JSON of an answer on one line, or why it does not match.
func (s *answerSchema) extract(answer string) (string, error) {
	answer = strings.TrimSpace(answer)
	if body, fenced := strings.CutPrefix(answer, "```"); fenced {
		_, body, _ = strings.Cut(body, "\n") // the language tag
		answer = strings.TrimSuffix(body, "```")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(answer)); err != nil {
		return "", fmt.Errorf("not JSON: %w", err)
	}
	answer = compact.String()
	if s.clean != nil {
		answer = jsonString.ReplaceAllStringFunc(answer, s.cleanString)
	}
	var value any
	if err := json.Unmarshal([]byte(answer), &value); err != nil {
		return "", fmt.Errorf("not JSON: %w", err)
	}
	if err := s.resolved.Validate(value); err != nil {
		return "", err
	}
	// Control characters above ASCII are legal in a JSON string but not safe
	// on a terminal; escaped they are the same JSON.
	var out strings.Builder
	for _, r := range answer {
		if unicode.IsControl(r) || isBidiControl(r) {
			_, _ = fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String(), nil
}

// redactWith sets what redacts the answers; without a schema nothing is needed.
func (s *answerSchema) redactWith(clean func(string) string) {
	if s != nil {
		s.clean = clean
	}
}

// output is the result text and the structured output of a turn. The answer of
// a finished one was redacted string by string before it was checked, so it is
// not redacted again as a whole.
func (s *answerSchema) output(redacted, answer string, failed bool) (string, json.RawMessage) {
	if s == nil || failed {
		return redacted, nil
	}
	return answer, json.RawMessage(answer)
}

// cleanString redacts one string literal of JSON.
func (s *answerSchema) cleanString(literal string) string {
	var text string
	if json.Unmarshal([]byte(literal), &text) != nil {
		return literal
	}
	cleaned := s.clean(text)
	if cleaned == text {
		return literal // spelled as the model did
	}
	out, _ := json.Marshal(cleaned) // a string always encodes
	return string(out)
}

// instruction tells the model about the schema; it goes with the prompt.
func (s *answerSchema) instruction() string {
	return "\n\nYour final answer must be only a JSON value that matches this JSON Schema, with no Markdown fence and no other text:\n" + string(s.raw)
}

// settle leaves only the JSON in the answer of a finished turn, or returns why
// it does not match. An unfinished turn has no answer to look at.
func (s *answerSchema) settle(outcome *agent.TurnOutcome) error {
	if outcome.Incomplete || outcome.StoppedByUser {
		return nil
	}
	answer, mismatch := s.extract(outcome.FinalMessage.Content)
	if mismatch != nil {
		return errors.New(ui.ClipOneLine(mismatch.Error(), 500))
	}
	outcome.FinalMessage.Content = answer
	return nil
}

// run sends the message and returns the turn. With a schema, an answer that
// does not match goes back once, now with the schema as the response format:
// some servers stop the model from calling tools while one is set.
func (in printInput) run(ctx context.Context, loop *agent.Loop, prompt string, hooks agent.TurnHooks) (agent.TurnOutcome, error) {
	show := hooks.OnStreamDelta
	if in.schema != nil {
		hooks.OnStreamDelta = nil // what is shown cannot be taken back
	}
	first, err := loop.RunTurnWithImages(ctx, prompt, in.images, hooks)
	if in.schema == nil || err != nil {
		return first, err
	}
	shown := func(out agent.TurnOutcome) (agent.TurnOutcome, error) {
		if show == nil {
			return out, nil
		}
		return out, show(llm.StreamEvent{TextDelta: out.FinalMessage.Content})
	}
	mismatch := in.schema.settle(&first)
	if mismatch == nil {
		return shown(first)
	}
	loop.RequireSchema(in.schema.raw)
	second, err := loop.RunTurn(ctx, "Your answer does not match the JSON Schema: "+mismatch.Error()+"\nAnswer again with only the corrected JSON value.", hooks)
	second.Steps += first.Steps
	if err != nil {
		return second, err
	}
	if mismatch = in.schema.settle(&second); mismatch != nil {
		second.Incomplete, second.Notice = true, schemaMismatchNote+mismatch.Error()
	}
	return shown(second)
}
