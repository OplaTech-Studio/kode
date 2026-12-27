package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const personSchema = `{
  "$defs": {"age": {"type": "integer", "minimum": 0}},
  "type": "object",
  "properties": {"name": {"type": "string"}, "age": {"$ref": "#/$defs/age"}},
  "required": ["name"], "additionalProperties": false
}`

func TestAnswerSchemaExtract(t *testing.T) {
	t.Parallel()

	schema, err := parseAnswerSchema(personSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, answer, want string }{
		{"plain", "{\"name\": \"An\",\n \"age\": 3}\n", `{"name":"An","age":3}`},
		{"fenced", "```json\n{\"name\": \"An\"}\n```", `{"name":"An"}`},
		{"text around it", `Here: {"name":"An"}`, ""},
		{"two values", `{"name":"An"} {"name":"Bo"}`, ""},
		{"missing", `{"age":3}`, ""},
		{"extra", `{"name":"An","x":1}`, ""},
		{"wrong type", `{"name":"An","age":"3"}`, ""},
		{"through the reference", `{"name":"An","age":-1}`, ""},
		{"empty", "", ""},
		{"only a fence", "```", ""},
		{"characters a terminal acts on", "{\"name\":\"a\u202eb\u009bc\"}", `{"name":"a\u202eb\u009bc"}`},
	} {
		got, err := schema.extract(tc.answer)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestJSONSchemaFlagRefusesABadSchema(t *testing.T) {
	t.Parallel()

	for _, schema := range []string{"", "{", "[]", "true", `{"$ref":"https://example.com/s.json"}`, `{"$ref":"#/$defs/gone"}`, `{"pattern":"("}`, `{"$schema":"http://json-schema.org/draft-04/schema#"}`} {
		if _, err := parseFlags([]string{"--json-schema", schema, "-p", "go"}); err == nil {
			t.Errorf("--json-schema %s was accepted", schema)
		}
	}
	if _, err := parseFlags([]string{"--json-schema", personSchema}); err == nil {
		t.Error("--json-schema without -p was accepted")
	}
}

// What JSON output redacts must neither break the JSON nor pass for an answer
// that matches the schema.
func TestSchemaHoldsForTheRedactedAnswer(t *testing.T) {
	t.Parallel()

	const key = "sk-live-0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, schema, answer, want string
	}{
		{"a key in a string", `{"required":["a","n"]}`, `{"a":"found ` + key + ` here","n":12345678901234567890}`, `{"a":"found [redacted] here","n":12345678901234567890}`},
		{"half a private key", `{"required":["a","n"]}`, `{"a":"holds -----BEGIN RSA PRIVATE KEY----- material","n":3}`, `{"a":"holds [redacted]","n":3}`},
		{"a key the schema asks for", `{"properties":{"a":{"pattern":"^sk-"}}}`, `{"a":"` + key + `"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reply := func(int) string { return tc.answer }
			run := runPrint(t, "", strings.NewReader(""), reply, "--json-schema", tc.schema, "--output-format", "json", "-p", "go")
			var result struct {
				IsError          bool `json:"is_error"`
				Result           string
				StructuredOutput json.RawMessage `json:"structured_output"`
			}
			if err := json.Unmarshal([]byte(run.stdout), &result); err != nil {
				t.Fatal(err)
			}
			if failed := tc.want == ""; result.IsError != failed || run.err == nil == failed || string(result.StructuredOutput) != tc.want || !failed && result.Result != tc.want {
				t.Errorf("result %+v (%s), error %v; want %s", result, result.StructuredOutput, run.err, tc.want)
			}
			if strings.Contains(run.stdout+run.stderr, "0123456789abcdef") {
				t.Error("the key was printed")
			}
		})
	}
}

// A turn that ended early has no answer to hold against the schema.
func TestSchemaLeavesAnUnfinishedTurnAlone(t *testing.T) {
	t.Parallel()

	schema, err := parseAnswerSchema(personSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []agent.TurnOutcome{{Incomplete: true}, {StoppedByUser: true}} {
		if err := schema.settle(&outcome); err != nil {
			t.Errorf("%+v: %v", outcome, err)
		}
	}
	long := agent.TurnOutcome{FinalMessage: llm.Message{Content: `{"name":"An","` + strings.Repeat("x", 5000) + `":1}`}}
	if err := schema.settle(&long); err == nil || len(err.Error()) > 510 {
		t.Errorf("the mismatch the model gets back is %d bytes long", len(err.Error()))
	}
}

func TestPrintAnswersInTheSchema(t *testing.T) {
	t.Parallel()

	const good, bad = "```json\n{\"name\": \"An\"}\n```", "An, I think"
	for _, tc := range []struct {
		name    string
		replies []string
		stdout  string // "" when the run fails
	}{
		{"at once", []string{good}, "{\"name\":\"An\"}\n"},
		{"after a correction", []string{bad, good}, "{\"name\":\"An\"}\n"},
		{"never", []string{bad, bad}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reply := func(turn int) string { return tc.replies[turn-1] }
			run := runPrint(t, "", strings.NewReader(""), reply, "--json-schema", personSchema, "-p", "who?")
			if len(run.requests) != len(tc.replies) || run.stdout != tc.stdout || errors.Is(run.err, errTurnIncomplete) != (tc.stdout == "") {
				t.Errorf("%d requests, stdout %q, error %v", len(run.requests), run.stdout, run.err)
			}
			if first := run.lastMessage(t, 0); !strings.HasPrefix(first, "who?") || !strings.Contains(first, `"additionalProperties":false`) {
				t.Errorf("the prompt does not carry the schema: %q", first)
			}
			for i, req := range run.requests {
				if asked := strings.Contains(string(req["response_format"]), `"json_schema"`); asked != (i > 0) {
					t.Errorf("request %d has response_format %s", i+1, req["response_format"])
				}
			}

			run = runPrint(t, "", strings.NewReader(""), reply, "--json-schema", personSchema, "--output-format", "json", "-p", "who?")
			var result struct {
				Subtype          string
				Result           string
				NumTurns         int                    `json:"num_turns"`
				StructuredOutput *struct{ Name string } `json:"structured_output"`
			}
			if err := json.Unmarshal([]byte(run.stdout), &result); err != nil {
				t.Fatal(err)
			}
			switch {
			case result.NumTurns != len(tc.replies):
				t.Errorf("num_turns %d", result.NumTurns)
			case tc.stdout == "" && (result.Subtype != "error_max_structured_output_retries" || result.StructuredOutput != nil || !strings.Contains(result.Result, "not JSON")):
				t.Errorf("result %+v", result)
			case tc.stdout != "" && (result.StructuredOutput == nil || result.StructuredOutput.Name != "An" || result.Result+"\n" != tc.stdout):
				t.Errorf("result %+v", result)
			}
		})
	}
}

// What stands in a stream cannot be taken back, so it has only the answer that matched.
func TestAStreamHasOnlyTheAnswerThatMatchesTheSchema(t *testing.T) {
	t.Parallel()
	reply := func(turn int) string {
		if turn == 1 {
			return `{"nope":1}`
		}
		return `{"answer":"yes"}`
	}
	run := runPrint(t, "", strings.NewReader(""), reply, "--json-schema", `{"type":"object","required":["answer"]}`, "--output-format", "stream-json", "-p", "go")
	var said strings.Builder
	for line := range strings.Lines(run.stdout) {
		var ev struct{ Type, Delta string }
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "assistant" {
			said.WriteString(ev.Delta)
		}
	}
	if run.err != nil || said.String() != `{"answer":"yes"}` {
		t.Errorf("the stream says %q, %v", said.String(), run.err)
	}
}
