package teamwork

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// explorerAnswer is what an explorer found out for a worker.
type explorerAnswer struct {
	Answer string   `json:"answer" jsonschema:"the answer to the question, with the names and facts the worker needs"`
	Places []string `json:"places" jsonschema:"files that matter, each as path:line, relative to the repository root"`
}

func (a *explorerAnswer) check() Problems {
	if strings.TrimSpace(a.Answer) == "" {
		return Problems{"answer is empty: answer the question"}
	}
	return nil
}

const workerDone = "done"

type workerAnswer struct {
	Status    string   `json:"status" jsonschema:"done when the task is finished, or blocked when you cannot finish it"`
	Summary   string   `json:"summary" jsonschema:"what you did, or what stops you, in a few sentences"`
	Claims    []string `json:"claims" jsonschema:"facts about your result that can be checked, one per item"`
	Decisions []string `json:"decisions" jsonschema:"choices others must know about, with the reason; may be empty"`
	Risks     []string `json:"risks" jsonschema:"what is unfinished or may go wrong; may be empty"`
}

func (a *workerAnswer) check() Problems {
	var out Problems
	if a.Status != workerDone && a.Status != "blocked" {
		out = append(out, fmt.Sprintf("status is %q: it must be done or blocked", a.Status))
	}
	if strings.TrimSpace(a.Summary) == "" {
		out = append(out, "summary is empty")
	}
	return out
}

// Severities of a finding.
const (
	severityBlocking = "blocking"
	severityMinor    = "minor"
)

type finding struct {
	Severity string `json:"severity" jsonschema:"blocking when the milestone must not pass like this, otherwise minor"`
	File     string `json:"file" jsonschema:"the file at fault, relative to the repository root, or empty when it is not in one file"`
	Line     int    `json:"line" jsonschema:"0 when no line is at fault"`
	Text     string `json:"text" jsonschema:"what is wrong, how you know, and what would be right"`
}

func (f finding) String() string {
	switch {
	case f.File == "":
		return f.Text
	case f.Line == 0:
		return f.File + ": " + f.Text
	}
	return fmt.Sprintf("%s:%d: %s", f.File, f.Line, f.Text)
}

const (
	verdictPass = "pass"
	verdictFail = "fail"
)

type gateAnswer struct {
	Verdict  string    `json:"verdict" jsonschema:"pass or fail"`
	Checked  []string  `json:"checked" jsonschema:"what you looked at or ran, one per item"`
	Findings []finding `json:"findings" jsonschema:"empty when nothing is wrong"`
}

func (a *gateAnswer) check() Problems {
	var out Problems
	if a.Verdict != verdictPass && a.Verdict != verdictFail {
		out = append(out, fmt.Sprintf("verdict is %q: it must be pass or fail", a.Verdict))
	}
	if !slices.ContainsFunc(a.Checked, func(s string) bool { return strings.TrimSpace(s) != "" }) {
		out = append(out, "checked is empty: say what you looked at")
	}
	for i := range a.Findings {
		f := &a.Findings[i]
		f.File = tidyFile(f.File)
		if f.Severity != severityBlocking && f.Severity != severityMinor {
			out = append(out, fmt.Sprintf("finding %d has the severity %q: it must be blocking or minor", i+1, f.Severity))
		}
		if strings.TrimSpace(f.Text) == "" {
			out = append(out, fmt.Sprintf("finding %d has no text", i+1))
		}
		if f.File != "" {
			if problem := pathProblem(f.File); problem != "" {
				out = append(out, fmt.Sprintf("the file of finding %d, %q, %s", i+1, f.File, problem))
			}
		}
	}
	if a.Verdict == verdictFail && len(a.blocking()) == 0 {
		out = append(out, "verdict is fail, but no finding is blocking: add the finding that makes it fail, or pass")
	}
	return out
}

func (a *gateAnswer) blocking() []finding {
	return slices.DeleteFunc(slices.Clone(a.Findings), func(f finding) bool { return f.Severity != severityBlocking })
}

type handoffAnswer struct {
	Decisions     []string `json:"decisions" jsonschema:"what the next milestone must know about choices made; may be empty"`
	Risks         []string `json:"risks" jsonschema:"what may go wrong later; may be empty"`
	Next          string   `json:"next" jsonschema:"what comes next and what to begin with, in a few sentences"`
	StopCondition string   `json:"stop_condition" jsonschema:"the stop condition of the specification that holds now, copied, or empty"`
}

func (a *handoffAnswer) check() Problems {
	if strings.TrimSpace(a.Next) == "" {
		return Problems{"next is empty: say what comes next"}
	}
	return nil
}

const (
	verdictMet    = "met"
	verdictNotMet = "not_met"
)

type requirementVerdict struct {
	ID      string `json:"id" jsonschema:"id of the requirement"`
	Verdict string `json:"verdict" jsonschema:"met, or not_met when it is not fulfilled or cannot be verified"`
	Reason  string `json:"reason" jsonschema:"the evidence for the verdict: a command and what it showed, or a file and what it holds"`
}

type successAnswer struct {
	Requirements []requirementVerdict `json:"requirements" jsonschema:"one entry for every requirement of the specification"`
	Open         []string             `json:"open" jsonschema:"what else the user must know: risks, gaps, unfinished parts; may be empty"`
}

func (a *successAnswer) check(spec *Spec) Problems {
	var out Problems
	seen := map[string]bool{}
	for _, v := range a.Requirements {
		if _, ok := spec.requirement(v.ID); !ok || seen[v.ID] {
			out = append(out, fmt.Sprintf("requirement %q is unknown or listed twice", v.ID))
		}
		seen[v.ID] = true
		if v.Verdict != verdictMet && v.Verdict != verdictNotMet {
			out = append(out, fmt.Sprintf("the verdict of %s is %q: it must be met or not_met", v.ID, v.Verdict))
		}
		if strings.TrimSpace(v.Reason) == "" {
			out = append(out, fmt.Sprintf("the verdict of %s has no reason", v.ID))
		}
	}
	for _, r := range spec.Requirements {
		if !seen[r.ID] {
			out = append(out, fmt.Sprintf("requirement %s has no verdict", r.ID))
		}
	}
	return out
}

// schemaOf is the JSON Schema of an answer.
func schemaOf[T any]() (json.RawMessage, error) {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		return nil, fmt.Errorf("schema of an answer: %w", err)
	}
	return json.Marshal(schema)
}

// decodeAnswer reads the one JSON object that an answer consists of and takes
// credentials out of its texts. Prose or a code fence may stand around it, but
// no other brace: an agent may quote a file that holds an answer, and a guess at
// which of two is meant could be made to pass a review. For the same reason no
// field may come twice, and one that nobody asked for is not dropped in silence.
func decodeAnswer(answer string, scrub func(string) string, into any) error {
	start := strings.IndexByte(answer, '{')
	if start < 0 {
		return errors.New("your answer holds no JSON object: answer with the JSON only")
	}
	dec := jsontext.NewDecoder(strings.NewReader(answer[start:]))
	raw, err := dec.ReadValue()
	if err != nil {
		return fmt.Errorf("your answer is not valid JSON, or has a { before it: %w", err)
	}
	if strings.Contains(answer[start+int(dec.InputOffset()):], "{") {
		return errors.New("there is a { outside of your JSON object: answer with one JSON object, and quote nothing around it")
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("your answer is not valid JSON: %w", err)
	}
	if raw, err = json.Marshal(scrubStrings(value, scrub)); err != nil {
		return fmt.Errorf("your answer cannot be kept: %w", err)
	}
	err = jsonv2.Unmarshal(raw, into, jsonv2.RejectUnknownMembers(true))
	wrong, ok := errors.AsType[*jsonv2.SemanticError](err)
	if !ok {
		return err
	}
	field := strings.TrimPrefix(string(wrong.JSONPointer), "/")
	if errors.Is(err, jsonv2.ErrUnknownName) {
		return fmt.Errorf("%s is no field of the answer: leave it out, and say what it holds in the fields that there are", field)
	}
	return fmt.Errorf("%s holds a JSON %s, which is the wrong type", field, wrong.JSONKind)
}

// scrubStrings scrubs every string of a decoded JSON value by itself: scrubbing
// its text as a whole would break the JSON.
func scrubStrings(value any, scrub func(string) string) any {
	switch v := value.(type) {
	case string:
		return scrub(v)
	case []any:
		for i := range v {
			v[i] = scrubStrings(v[i], scrub)
		}
	case map[string]any:
		for key := range v {
			v[key] = scrubStrings(v[key], scrub)
		}
	}
	return value
}

// shorten keeps the start of a text on one line.
func shorten(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	return textutil.TruncateUTF8(s, limit) + "..."
}

// shortenOutput keeps the start and, above all, the end of a command's output,
// where most programs say what went wrong.
func shortenOutput(s string) string {
	const head, tail = 1 << 10, 5 << 10
	if len(s) <= head+tail {
		return s
	}
	return textutil.TruncateUTF8(s, head) + fmt.Sprintf("\n... %d bytes left out ...\n", len(s)-head-tail) + textutil.TailUTF8(s, tail)
}
