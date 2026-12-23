package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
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

	for _, schema := range []string{"", "{", "[]", "true", `{"$ref":"https://example.com/s.json"}`, `{"$ref":"#/$defs/gone"}`, `{"pattern":"("}`} {
		if _, err := parseFlags([]string{"--json-schema", schema, "-p", "go"}); err == nil {
			t.Errorf("--json-schema %s was accepted", schema)
		}
	}
	if _, err := parseFlags([]string{"--json-schema", personSchema}); err == nil {
		t.Error("--json-schema without -p was accepted")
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
