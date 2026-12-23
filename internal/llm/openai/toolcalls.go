package openai

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const maxToolCallsPerTurn = 128

type wireToolCallDelta struct {
	Index    int                  `json:"index"`
	ID       string               `json:"id"`
	Function wireToolCallFunction `json:"function"`
}

type toolCallBuilder struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

// startsAnother reports whether d opens a new call although it carries b's
// index: some endpoints send every parallel call whole, all with index 0 or
// none. A new id alone does not say so while b's arguments are incomplete.
func (b *toolCallBuilder) startsAnother(d wireToolCallDelta) bool {
	return b.id != "" && d.ID != "" && d.ID != b.id && d.Function.Name != "" &&
		(b.args.Len() == 0 || json.Valid([]byte(b.args.String())))
}

// toolCallAssembler joins streamed deltas into calls. The zero value is ready.
type toolCallAssembler struct {
	calls  []*toolCallBuilder       // in order of arrival
	latest map[int]*toolCallBuilder // the call each index adds to
}

func (a *toolCallAssembler) add(d wireToolCallDelta) error {
	if d.Index < 0 || d.Index >= maxToolCallsPerTurn {
		return fmt.Errorf("tool call index %d out of bounds [0, %d)", d.Index, maxToolCallsPerTurn)
	}
	b := a.latest[d.Index]
	if b == nil || b.startsAnother(d) {
		if len(a.calls) == maxToolCallsPerTurn {
			return fmt.Errorf("more than %d tool calls in one reply", maxToolCallsPerTurn)
		}
		b = &toolCallBuilder{index: d.Index}
		a.calls = append(a.calls, b)
		if a.latest == nil {
			a.latest = make(map[int]*toolCallBuilder)
		}
		a.latest[d.Index] = b
	}
	if d.ID != "" {
		b.id = d.ID
	}
	// OpenAI sends the name once; some compatible proxies repeat it in every
	// delta, so keep the first instead of concatenating.
	if b.name == "" {
		b.name = d.Function.Name
	}
	b.args.WriteString(d.Function.Arguments)
	return nil
}

// finish returns the calls by index, those that share one as they arrived.
func (a *toolCallAssembler) finish() ([]llm.ToolCall, error) {
	if len(a.calls) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(a.calls, func(x, y *toolCallBuilder) int {
		return cmp.Compare(x.index, y.index)
	})

	calls := make([]llm.ToolCall, len(a.calls))
	seen := make(map[string]bool, len(a.calls))
	for i, b := range a.calls {
		name := strings.TrimSpace(b.name)
		if name == "" {
			return nil, fmt.Errorf("incomplete tool call at index %d: missing function name", b.index)
		}
		// Invalid arguments (a reply cut at the token limit) are kept as sent:
		// the agent loop answers the call with an error so the model can retry.
		rawArgs := strings.TrimSpace(b.args.String())
		if rawArgs == "" {
			rawArgs = "{}"
		}
		// A missing or repeated id would pair results with the wrong call, and
		// some proxies reject ids seen earlier in the conversation, so generate
		// a random one instead of call_<index>.
		id := b.id
		if id == "" || seen[id] {
			id = "call_" + rand.Text()
		}
		seen[id] = true
		calls[i] = llm.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: rawArgs,
		}
	}
	return calls, nil
}
