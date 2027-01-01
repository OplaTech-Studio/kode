package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// repeatsNoted is how many equal steps in a row the model is told about,
	// and repeatsStopped how many end the turn.
	repeatsNoted   = 3
	repeatsStopped = 10

	repeatedStepsNote = "[stopped: the same tool call gave the same result 10 times in a row]"
)

// repeatedSteps counts steps in a row that made the same calls and got the same
// results: such a turn goes nowhere and is paid for all the same.
type repeatedSteps struct {
	last  string
	count int
}

// savedLog is the part of a long result that names the file with all of it, a new one
// each time.
var savedLog = regexp.MustCompile(`full log saved to \S+`)

// mayWait reports whether a call that keeps giving the same result can still be
// getting somewhere: a check on something that runs elsewhere.
func mayWait(c llm.ToolCall) bool {
	return c.Name == "bash" || c.Name == "bash_output" || c.Name == "web_fetch" || strings.HasPrefix(c.Name, "mcp__") || strings.HasPrefix(c.Name, "terminal_")
}

// actsOnScreen reports whether a call changes what its result does not show.
func actsOnScreen(c llm.ToolCall) bool {
	return strings.HasPrefix(c.Name, "browser_") || strings.HasPrefix(c.Name, "debug_") || strings.HasPrefix(c.Name, "desktop_")
}

// add takes a finished step and returns a note for the model, or "", and
// whether the turn goes on.
func (r *repeatedSteps) add(calls []llm.ToolCall, results []llm.Message) (note string, next batchContinuation) {
	var step strings.Builder
	for i, c := range calls {
		_, _ = fmt.Fprintf(&step, "%q %q %q\n", c.Name, c.Arguments, savedLog.ReplaceAllString(results[i].Content, ""))
	}
	if step.String() != r.last {
		r.last, r.count = step.String(), 0
	}
	r.count++
	if r.count < repeatsNoted || slices.ContainsFunc(calls, actsOnScreen) {
		return "", batchContinue
	}
	if r.count >= repeatsStopped && !slices.ContainsFunc(calls, mayWait) {
		next = batchRepeated
	}
	return fmt.Sprintf("\n\n[kode: this call gave the same result %d times in a row. If you are waiting for something, wait longer before the next check. Otherwise do something else, or say what is missing.]", r.count), next
}

const (
	loneStepsNoted = 3 // steps in a row before the model is told
	loneStepsAgain = 8 // and before it is told once more
)

// loneSteps counts steps in a row with a single call that could have had company.
type loneSteps struct{ count int }

// looksAround matches a command that only reads.
var looksAround = regexp.MustCompile(`^\s*(?:cd\s+\S+\s*(?:&&|;)\s*)?(?:sed -n|grep|rg|cat|head|tail|ls|find|wc|git (?:log|show|diff|status|blame|grep))\b`)

func couldHaveCompany(c llm.ToolCall) bool {
	switch c.Name {
	case "read_file", "grep", "glob", "edit_file", "write_file":
		return true
	case "bash":
		var args struct {
			Command string `json:"command"`
		}
		return json.Unmarshal([]byte(c.Arguments), &args) == nil && looksAround.MatchString(args.Command)
	}
	return false
}

// add takes the calls of a finished step and returns a note for the model, or "". Each
// step sends the whole conversation again, and models that can send several calls at
// once mostly send one.
func (l *loneSteps) add(calls []llm.ToolCall) string {
	if len(calls) != 1 || !couldHaveCompany(calls[0]) {
		l.count = 0
		return ""
	}
	l.count++
	if l.count < loneStepsNoted || (l.count-loneStepsNoted)%loneStepsAgain != 0 {
		return ""
	}
	return fmt.Sprintf("\n\n[kode: your last %d steps had one call each. Send calls that do not need each other's results together in one step: all the reads and searches you can already name, all the edits you have already decided on.]", l.count)
}
