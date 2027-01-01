package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// A turn can go nowhere in a circle of several steps as well as with a single one. Each
// letter is a step: the same letter is the same call with the same result.
func TestACircleOfStepsIsNoticed(t *testing.T) {
	t.Parallel()
	reads := func(rune) string { return "read_file" }
	polls := func(step rune) string { return map[bool]string{true: "bash", false: "read_file"}[step == 'a'] }
	for name, tc := range map[string]struct {
		steps       string
		tool        func(rune) string
		noted, ends int // the first step with a note, and the one that ends the turn; 0 for none
		pauses      string
	}{
		"one step":                          {strings.Repeat("a", 12), reads, 3, 10, ""},
		"two steps":                         {strings.Repeat("ab", 8), reads, 6, 11, ""},
		"three steps, after others":         {"xyz" + strings.Repeat("abc", 8), reads, 12, 15, ""},
		"a dozen steps":                     {strings.Repeat("abcdefghijkl", 3), reads, 24, 36, "1s 2s 4s 8s 16s 32s 1m0s 1m0s 1m0s 1m0s 1m0s 1m0s 1m0s"},
		"the same files once more":          {"abcdefghijklabcdefghijk", reads, 0, 0, ""},
		"edits and tests":                   {"atbtctdtetftgthtitjtktltmt", reads, 0, 0, ""},
		"something new resets it":           {"ababxababyababzabab", reads, 0, 0, ""},
		"a circle that waits for a command": {strings.Repeat("ab", 12), polls, 6, 0, "1s 2s 4s 8s 16s 32s 1m0s 1m0s 1m0s 1m0s 1m0s"},
		"a key pressed thirty times":        {strings.Repeat("a", 30), func(rune) string { return "browser_act" }, 0, 0, ""},
		"a key pressed all night":           {strings.Repeat("a", 53), func(rune) string { return "browser_act" }, 0, 0, "1s 2s 4s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var r repeatedSteps
			var pauses []string
			noted, ends := 0, 0
			for i, step := range tc.steps {
				note, next, wait := r.add([]llm.ToolCall{{Name: tc.tool(step), Arguments: string(step)}}, []llm.Message{{Content: "same"}})
				if note != "" && noted == 0 {
					noted = i + 1
				}
				if wait > 0 {
					pauses = append(pauses, wait.String())
				}
				if next != batchContinue {
					ends = i + 1
					break
				}
			}
			if got := strings.Join(pauses, " "); noted != tc.noted || ends != tc.ends || got != tc.pauses {
				t.Errorf("noted at %d, ended at %d, waits %q; want %d, %d and %q", noted, ends, got, tc.noted, tc.ends, tc.pauses)
			}
		})
	}
	var r repeatedSteps
	note := ""
	for _, step := range strings.Repeat("ab", 4) {
		note, _, _ = r.add([]llm.ToolCall{{Name: "read_file", Arguments: string(step)}}, []llm.Message{{Content: "same"}})
	}
	if !strings.Contains(note, "the last 6 steps brought nothing new") || !strings.Contains(note, "circle of 2 steps") {
		t.Errorf("the model reads %q", note)
	}
}

// Who stops a turn that waits, or says something to it, does not wait for the end of that.
func TestAPauseEndsAtOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		said []string
		stop bool
	}{"a message": {said: []string{"look elsewhere"}}, "the user stops it": {stop: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			paused, looks := time.Duration(0), 0
			r := &turnRun{ctx: ctx, spend: &turnSpend{repeated: repeatedSteps{idle: 14}}, hooks: TurnHooks{
				OnPause: func(wait time.Duration, steps int) {
					if paused = wait; steps != 14 {
						t.Errorf("after %d steps", steps)
					}
					if tc.stop {
						stop()
					}
				},
				TakeUserMessages: func() []string {
					if looks++; looks == 1 {
						return nil
					}
					return tc.said
				},
			}}
			r.betweenSteps(nil, config.ModelSpec{}, time.Hour)
			if paused != time.Hour {
				t.Error("nobody sees that it waits")
			}
			if heard := len(r.history) == 1 && r.history[0].Content == "look elsewhere" && r.spend.repeated.idle == 0; heard == tc.stop {
				t.Errorf("the history is %+v, and %d steps count", r.history, r.spend.repeated.idle)
			}
		})
	}
}
