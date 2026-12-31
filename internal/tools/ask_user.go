package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxAskQuestions = 4
	minAskOptions   = 2
	maxAskOptions   = 6

	// Field caps keep the dialog inside a terminal: a header fits a tab, a
	// label one row, a question or description a few wrapped rows.
	maxAskHeaderRunes = 16
	maxAskLabelRunes  = 80
	maxAskTextRunes   = 300
)

// UserAsker prompts the user with interactive open questions (implemented by *ui.Prompter).
type UserAsker interface {
	CanAnswer() bool
	AskUser(ctx context.Context, req ui.AskPrompt) (ui.AskResult, error)
}

type askUserTool struct {
	st *sharedFSState
}

func newAskUserTool(st *sharedFSState) *askUserTool {
	return &askUserTool{st: st}
}

type askUserArgs struct {
	Questions []askQuestionArg `json:"questions"`
}

type askQuestionArg struct {
	Header      string         `json:"header,omitempty"`
	Question    string         `json:"question"`
	Options     []askOptionArg `json:"options"`
	MultiSelect bool           `json:"multi_select,omitempty"`
}

type askOptionArg struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

func (*askUserTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "ask_user",
		Description: "Ask the user 1 to 4 concise clarifying multiple-choice questions in an interactive tabbed dialog (an automatic 'Type something else' custom-text option is always added).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "questions": {
      "type": "array",
      "minItems": 1,
      "maxItems": 4,
      "description": "1 to 4 concise clarifying questions to ask the user.",
      "items": {
        "type": "object",
        "properties": {
          "header": {
            "type": "string",
            "description": "Short tab label (max ~16 chars, e.g. 'Auth', 'Route')."
          },
          "question": {
            "type": "string",
            "description": "The full clarifying question to display."
          },
          "options": {
            "type": "array",
            "minItems": 2,
            "maxItems": 6,
            "description": "Selectable choices; place the recommended option first with '(Recommended)'.",
            "items": {
              "type": "object",
              "properties": {
                "label": {
                  "type": "string",
                  "description": "Concise option title."
                },
                "description": {
                  "type": "string",
                  "description": "Brief explanation of behavior or trade-offs."
                }
              },
              "required": ["label"]
            }
          },
          "multi_select": {
            "type": "boolean",
            "description": "Set true when multiple options may be selected together."
          }
        },
        "required": ["question", "options"]
      }
    }
  },
  "required": ["questions"]
}`),
	}
}

func (*askUserTool) Risk(json.RawMessage) (RiskLevel, string) {
	// The label stays bare: the finished call's status line adds the answer
	// count, and a question count beside it would read as a second summary.
	return RiskReadOnly, "ask_user"
}

// Deny implements Denier.
func (t *askUserTool) Deny(ctx context.Context, _ json.RawMessage) *CallOutput {
	if !AgentFromContext(ctx, t.st.defaultAuth, t.st.defaultTracker).IsSubagent {
		return nil
	}
	return &CallOutput{
		Content: "ask_user is only available to the main agent; return any open questions in your summary for the main agent to ask the user",
		Summary: "sub-agent blocked",
		IsError: true,
	}
}

func (t *askUserTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if denied := t.Deny(ctx, raw); denied != nil {
		return *denied, nil
	}

	in, decodeFail := DecodeToolArgs[askUserArgs](raw, "ask_user")
	if decodeFail != nil {
		decodeFail.Summary = "invalid arguments"
		return *decodeFail, nil
	}
	prompt, invalidMsg := validateAskPrompt(in)
	if invalidMsg != "" {
		return CallOutput{
			Content: invalidMsg,
			Summary: "the question of the model was incomplete, so it was not shown",
			IsError: true,
		}, nil
	}

	asker, ok := t.st.approver.(UserAsker)
	if !ok || !ui.CanAsk(ctx, asker) {
		return CallOutput{
			Content: "cannot ask interactive questions in non-interactive mode; state your assumptions concisely and proceed or report the ambiguity in your final reply",
			Summary: "non-interactive",
			IsError: true,
		}, nil
	}

	t.st.hooks.NotifyApprovalNeeded(ctx, "ask_user requires user input")
	res, err := asker.AskUser(ctx, prompt)
	if err != nil {
		if errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled) {
			return CallOutput{
				Content:      "user interrupted the question prompt",
				Summary:      "interrupted",
				IsError:      true,
				UserRejected: true,
			}, err
		}
		return CallOutput{
			Content: fmt.Sprintf("ask_user failed: %v", err),
			Summary: "prompt error",
			IsError: true,
		}, nil
	}
	if res.Away {
		return CallOutput{
			Content: "nobody answered: the user is away. Do not ask again. Take the most sensible assumption, go on, and name it in your final reply",
			Summary: "nobody answered",
			IsError: true,
		}, nil
	}
	if res.Headless {
		return CallOutput{
			Content: "cannot ask interactive questions in non-interactive (-p) mode; state your assumptions concisely and proceed or report the ambiguity in your final reply",
			Summary: "non-interactive",
			IsError: true,
		}, nil
	}
	if res.Cancelled {
		return CallOutput{
			Content: "user cancelled the question dialog without answering; pause and ask how they want to proceed or wait for their next instruction",
			Summary: "cancelled",
			IsError: true, UserRejected: true, Feedback: "closed without an answer",
		}, nil
	}

	type answerPayload struct {
		Header   string   `json:"header"`
		Question string   `json:"question"`
		Selected []string `json:"selected,omitempty"`
		Custom   string   `json:"custom,omitempty"`
	}
	payload := struct {
		Answers []answerPayload `json:"answers"`
	}{
		Answers: make([]answerPayload, len(res.Answers)),
	}
	for i, a := range res.Answers {
		payload.Answers[i] = answerPayload{
			Header:   a.Header,
			Question: a.Question,
			Selected: a.Selected,
			Custom:   a.Custom,
		}
	}
	encoded, _ := json.MarshalIndent(payload, "", "  ")
	n := len(res.Answers)
	return CallOutput{
		Content: string(encoded),
		Summary: fmt.Sprintf("%d %s", n, textutil.Plural(n, "answer", "answers")),
	}, nil
}

func validateAskPrompt(in askUserArgs) (ui.AskPrompt, string) {
	if len(in.Questions) == 0 || len(in.Questions) > maxAskQuestions {
		return ui.AskPrompt{}, fmt.Sprintf("ask_user requires between 1 and %d questions (got %d)", maxAskQuestions, len(in.Questions))
	}
	questions := make([]ui.AskQuestion, 0, len(in.Questions))
	for i, q := range in.Questions {
		qText := askText(q.Question, maxAskTextRunes)
		if qText == "" {
			return ui.AskPrompt{}, fmt.Sprintf("question %d must have non-empty question text", i+1)
		}
		if len(q.Options) < minAskOptions || len(q.Options) > maxAskOptions {
			return ui.AskPrompt{}, fmt.Sprintf("question %d must have between %d and %d options (got %d)", i+1, minAskOptions, maxAskOptions, len(q.Options))
		}
		opts := make([]ui.AskOption, 0, len(q.Options))
		for j, opt := range q.Options {
			lbl := askText(opt.Label, maxAskLabelRunes)
			if lbl == "" {
				return ui.AskPrompt{}, fmt.Sprintf("question %d option %d must have a non-empty label", i+1, j+1)
			}
			opts = append(opts, ui.AskOption{
				Label:       lbl,
				Description: askText(opt.Description, maxAskTextRunes),
			})
		}
		questions = append(questions, ui.AskQuestion{
			Header:      askText(q.Header, maxAskHeaderRunes),
			Question:    qText,
			Options:     opts,
			MultiSelect: q.MultiSelect,
		})
	}
	return ui.AskPrompt{Questions: questions}, ""
}

// askText flattens model text for the dialog: line breaks and other runs of
// whitespace become one space, control characters are dropped, and text over
// maxRunes is cut with "…".
func askText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > maxRunes {
		return string(r[:maxRunes-1]) + "…"
	}
	return s
}
