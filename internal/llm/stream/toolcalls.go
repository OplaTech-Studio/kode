package stream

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

// ToolCallDelta is a part of a tool call. Parts with the same Index are joined:
// the arguments add up, the first name and the last ID count. A call without an
// ID gets one.
type ToolCallDelta struct {
	Index     int
	ID        string
	Name      string
	Arguments string
	Counted   bool // the arguments were counted as they came, see Reply.Wrote
}

type toolCallBuilder struct {
	index int
	id    string
	name  string
	args  strings.Builder
	// loop holds the shortened arguments once they repeat themselves.
	loop watched
}

// startsAnother reports whether d opens a new call although it carries b's
// index: some endpoints send every parallel call whole, all with index 0 or
// none. A new id alone does not say so while b's arguments are incomplete.
func (b *toolCallBuilder) startsAnother(d ToolCallDelta) bool {
	return b.id != "" && d.ID != "" && d.ID != b.id && d.Name != "" &&
		(b.args.Len() == 0 || json.Valid([]byte(b.args.String())))
}

// toolCallAssembler joins streamed deltas into calls. The zero value is ready.
type toolCallAssembler struct {
	calls  []*toolCallBuilder       // in order of arrival
	latest map[int]*toolCallBuilder // the call each index adds to
}

// add reports whether the arguments of the call have come to repeat themselves.
func (a *toolCallAssembler) add(d ToolCallDelta) (looping bool, err error) {
	if d.Index < 0 || d.Index >= maxToolCallsPerTurn {
		return false, fmt.Errorf("tool call index %d out of bounds [0, %d)", d.Index, maxToolCallsPerTurn)
	}
	b := a.latest[d.Index]
	if b == nil || b.startsAnother(d) {
		if len(a.calls) == maxToolCallsPerTurn {
			return false, fmt.Errorf("more than %d tool calls in one reply", maxToolCallsPerTurn)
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
		b.name = d.Name
	}
	b.args.WriteString(d.Arguments)
	return b.loop.loops(b.args.String(), len(d.Arguments), callWindow), nil
}

// finish returns the calls by index, those that share one as they arrived. cut
// says that the answer broke off.
func (a *toolCallAssembler) finish(cut bool) ([]llm.ToolCall, error) {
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
			return nil, fmt.Errorf("%w: incomplete tool call at index %d: missing function name", llm.ErrGarbled, b.index)
		}
		// Invalid arguments (a reply cut at the token limit) are kept as sent:
		// the agent loop answers the call with an error so the model can retry.
		// So it is with one that was cut before any arrived: it is not a call
		// without arguments.
		rawArgs := strings.TrimSpace(cmp.Or(b.loop.text, b.args.String()))
		if rawArgs == "" {
			rawArgs = "{}"
			if cut {
				rawArgs = "{"
			}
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
