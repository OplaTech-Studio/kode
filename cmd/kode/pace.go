package main

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// samePatience is how many turns in a row may see what the one before saw until the
	// next one has to wait.
	samePatience = 2
	// manyTurns is after how many turns in a row that nobody asked for each waits slowly,
	// whatever it saw.
	manyTurns, slowly = 50, 10 * time.Minute
	longestWake       = time.Hour
)

// pace spreads the turns that begin without the user, by a time that the model has set or
// by what ends in the background. Each costs money, and nobody may be watching: a server
// that dies again and again must not talk to the model all night. But neither may a night's
// work end for a limit. So turns that see nothing new come after longer and longer waits,
// up to an hour, and never stop.
type pace struct {
	now   func() time.Time
	woken string // what began the turn at work, "" for one of the user
	last  time.Time
	saw   [sha256.Size]byte
	same  int // turns in a row that saw what the one before saw
	inRow int
}

// userCame begins anew: somebody is there. It leaves the clock alone, which who waits looks at.
func (p *pace) userCame() {
	p.woken, p.last, p.saw, p.same, p.inRow = "", time.Time{}, [sha256.Size]byte{}, 0, 0
}

// woke notes that text begins a turn.
func (p *pace) woke(text string) { p.woken, p.last, p.inRow = text, p.now().Round(0), p.inRow+1 }

// turnOver looks whether a turn that nobody asked for saw or did anything new.
func (p *pace) turnOver(history []llm.Message) {
	if p.woken == "" {
		return
	}
	saw := sha256.Sum256([]byte(whatTurnSaw(p.woken, history)))
	if p.woken = ""; saw != p.saw {
		p.same = 0
	} else {
		p.same++
	}
	p.saw = saw
}

// gap is how long the next turn has to wait after the last one that was woken.
func (p *pace) gap() (gap time.Duration) {
	if over := p.same - samePatience; over >= 0 {
		gap = slower(over)
	}
	if p.inRow >= manyTurns {
		gap = max(gap, slowly)
	}
	return gap
}

// slower is the wait before a turn after over turns too many that saw nothing new.
func slower(over int) time.Duration { return min(2*time.Minute<<min(over, 10), longestWake) }

// soonest is when the next turn may begin, by the clock on the wall.
func (p *pace) soonest() time.Time { return p.last.Round(0).Add(p.gap()) }

// wakeAfter calls wake when wait is over, and says when that is. Both go by the clock on the wall. That of
// a timer, by which two times of time.Now are compared as well, stands still while the computer sleeps: a
// laptop that was closed in a pause of an hour would wait for the rest of it in the morning.
func wakeAfter(wait time.Duration, wake func()) (due time.Time, stop func()) {
	due = time.Now().Round(0).Add(wait)
	over, end := llm.Later(wait)
	ended := make(chan struct{})
	go func() {
		defer crash.Recover()
		select {
		case <-over:
			wake()
		case <-ended:
		}
	}()
	return due, sync.OnceFunc(func() { end(); close(ended) })
}

// whatTurnSaw is what woke the last turn of history, what it called and what came back. The
// numbers of what came back are left out: a time or a percentage that has moved on is nothing new
// by itself. Those of a call stay, as one for the next piece of a list does something else.
func whatTurnSaw(woken string, history []llm.Message) string {
	text, _ := turnActivity(woken, history, func(s string) string {
		return anyNumber.ReplaceAllString(s, "0")
	})
	return text
}

// turnActivity returns what woke the last turn of history (if non-empty), its non-wake tool
// calls and its tool results passed through clean, and reports whether the turn made any tool call.
func turnActivity(woken string, history []llm.Message, clean func(string) string) (string, bool) {
	var b strings.Builder
	came := func(text string) { b.WriteString("\n" + clean(text)) }
	if woken != "" {
		came(woken)
	}
	at := len(history)
	for at > 0 && history[at-1].Role != llm.RoleUser {
		at--
	}
	wakes := map[string]bool{} // its reason is worded anew each time
	hasCalls := false
	for _, m := range history[at:] {
		for _, c := range m.ToolCalls {
			if wakes[c.ID] = setsWake(c); !wakes[c.ID] {
				hasCalls = true
				b.WriteString("\n" + c.Name + c.Arguments)
			}
		}
		if m.Role == llm.RoleTool && !wakes[m.ToolCallID] {
			came(m.Content)
		}
	}
	return b.String(), hasCalls
}

func setsWake(c llm.ToolCall) bool {
	var used struct{ Name, Tool string }
	_ = json.Unmarshal([]byte(c.Arguments), &used)
	return c.Name == wakeToolName || used.Name == wakeToolName || used.Tool == wakeToolName
}
