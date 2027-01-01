package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// repeatsNoted is how often a step comes, with nothing new since, until the model is
	// told, and repeatsStopped how many such steps in a row end the turn.
	repeatsNoted   = 3
	repeatsStopped = 10
	// repeatsSeen is how many different steps are remembered: the longest circle that is noticed.
	repeatsSeen = 12
	// repeatsSlowed is after how many steps in a row that brought nothing new each waits
	// before the next one, and actsSlowed the same where they pressed keys: thirty times
	// the same key is no wonder.
	repeatsSlowed, actsSlowed = 12, 50
	longestPause              = time.Minute

	repeatedStepsNote = "[stopped: the same tool call gave the same result 10 times in a row]"
	circlingNote      = "[stopped: the same few tool calls were made again and again, with the same results]"
)

// repeatedSteps watches for steps in a row that only make calls again that a step shortly
// before made, and get the same results: such a turn goes nowhere and is paid for all the
// same. It may be one step again and again, or a circle of several.
type repeatedSteps struct {
	recent []string // the last steps that differ from each other, the latest at the end
	// The rest is since a step last brought something new, that one included.
	times       map[string]int // how often each step came
	idle        int            // how many brought nothing new
	waits, acts bool           // whether a call was one that mayWait, or actsOnScreen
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

// add takes a finished step and returns a note for the model, or "", whether the turn
// goes on, and how long it has to wait before the next step.
func (r *repeatedSteps) add(calls []llm.ToolCall, results []llm.Message) (note string, next batchContinuation, wait time.Duration) {
	var made strings.Builder
	for i, c := range calls {
		_, _ = fmt.Fprintf(&made, "%q %q %q\n", c.Name, c.Arguments, savedLog.ReplaceAllString(results[i].Content, ""))
	}
	step := made.String()
	if at := slices.Index(r.recent, step); at >= 0 {
		r.recent = slices.Delete(r.recent, at, at+1)
		r.idle++
	} else {
		*r = repeatedSteps{recent: r.recent, times: map[string]int{}}
	}
	r.recent = append(r.recent, step)
	r.recent = r.recent[max(0, len(r.recent)-repeatsSeen):]
	r.times[step]++
	r.waits = r.waits || slices.ContainsFunc(calls, mayWait)
	r.acts = r.acts || slices.ContainsFunc(calls, actsOnScreen)

	slowed := repeatsSlowed
	if r.acts {
		slowed = actsSlowed
	}
	if over := r.idle - slowed; over >= 0 {
		wait = min(time.Second<<min(over, 10), longestPause)
	}
	if r.times[step] < repeatsNoted && wait == 0 || r.acts {
		return "", batchContinue, wait
	}
	said, end := fmt.Sprintf("this call gave the same result %d times in a row.", r.times[step]), batchRepeated
	if n := len(r.times); n > 1 {
		said, end = fmt.Sprintf("the last %d steps brought nothing new: you go round in a circle of %d steps, which give the same results each time.", r.idle, n), batchCircled
	}
	// A circle has to come round again too: a model may read once more what has left its context.
	if r.idle+1 >= repeatsStopped && r.times[step] >= repeatsNoted && !r.waits {
		next = end
	}
	return "\n\n[kode: " + said + " If you are waiting for something, wait longer before the next check. Otherwise do something else, or say what is missing.]", next, wait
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
