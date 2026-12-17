package ui

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer is safe to read while the spinner goroutine writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// cursorVisibility matches the hide and show cursor sequences, which leave
// nothing on screen.
var cursorVisibility = regexp.MustCompile(`\x1b\[\?25[hl]`)

// screenText replays carriage-return erase-line sequences the way a terminal
// does, returning what stays in the scrollback.
func screenText(raw string) string {
	raw = cursorVisibility.ReplaceAllString(raw, "")
	var out strings.Builder
	for i, part := range strings.Split(raw, "\r\x1b[2K") {
		if i > 0 {
			s := out.String()
			out.Reset()
			out.WriteString(s[:strings.LastIndex(s, "\n")+1])
		}
		out.WriteString(part)
	}
	return out.String()
}

func TestActivityPrintsDoneLinesInCallOrder(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), false, nil)
	call := func(agent string, step, idx, count int) ToolCall {
		return ToolCall{Agent: agent, Label: agent + " call " + string(rune('0'+idx)), Step: step, Index: idx, Count: count}
	}

	a.Done(call("main", 1, 2, 3), "", false)
	if out.Len() != 0 {
		t.Fatalf("call 2 printed before calls 0 and 1:\n%s", out.String())
	}
	a.Done(call("task-1", 1, 0, 1), "", false) // another agent's step is independent
	a.Done(call("main", 1, 0, 3), "", false)
	a.Done(call("main", 1, 1, 3), "", false)

	want := "  ✓ [task-1] task-1 call 0\n  ✓ main call 0\n  ✓ main call 1\n  ✓ main call 2\n"
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}

	// A call that never finishes (an error ended the step) must not swallow
	// the lines after it: Finish prints them.
	out.Reset()
	a.Done(call("main", 2, 1, 2), "", false)
	a.Finish()
	if out.String() != "  ✓ main call 1\n" {
		t.Fatalf("Finish left buffered lines unprinted: %q", out.String())
	}
	if strings.Contains(out.String(), "\r") {
		t.Fatalf("no spinner control codes without animation: %q", out.String())
	}
}

func TestActivitySpinnerLineIsTransient(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 40 })
	start := time.Unix(1000, 0)
	var nowMu sync.Mutex
	now := start
	a.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	advance := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	bash := ToolCall{Agent: "main", Label: "bash: go test ./...", Step: 1, Index: 0, Count: 2}
	a.Start(bash)
	if got := screenText(out.String()); !strings.Contains(got, "bash go test ./...") || strings.Contains(got, "(0s)") {
		t.Fatalf("running line = %q, want the label without a zero timer", got)
	}

	advance(3 * time.Second)
	a.Start(ToolCall{Agent: "task-1", Label: "read_file a.go", Step: 1, Index: 0, Count: 1})
	if got := screenText(out.String()); !strings.Contains(got, "running 2 tools… (3s)") {
		t.Fatalf("parallel running line = %q", got)
	}

	a.Info("note between lines")
	a.Done(bash, "exit 0", false)
	a.Done(ToolCall{Agent: "task-1", Label: "read_file a.go", Step: 1, Index: 0, Count: 1}, "", false)
	a.Finish()

	want := "  note between lines\n  ✓ bash go test ./... (exit 0)\n  ✓ [task-1] read_file a.go\n"
	got := screenText(out.String())
	if got != want {
		t.Fatalf("scrollback = %q, want %q (no spinner remnants)", got, want)
	}
}

func TestActivityHoldClearsSpinnerUntilReleased(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 20 })
	a.Start(ToolCall{Agent: "main", Label: "bash: sleep 5 && a very long command", Step: 1, Index: 0, Count: 1})
	if got := screenText(out.String()); len([]rune(got)) > 19 {
		t.Fatalf("running line %q is wider than 19 columns and would wrap", got)
	}

	release := a.hold()
	if got := screenText(out.String()); got != "" {
		t.Fatalf("spinner still on screen while a prompt holds the output: %q", got)
	}
	release()
	if got := screenText(out.String()); !strings.Contains(got, "bash sleep 5") {
		t.Fatalf("spinner not redrawn after the prompt: %q", got)
	}
	a.Finish()
	if got := screenText(out.String()); got != "" {
		t.Fatalf("Finish left the spinner line: %q", got)
	}
	var nilActivity *Activity
	nilActivity.hold()()
}

func TestToolStatusStaysOnOneLine(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	NewRenderer(&out, NewStyles(true)).ToolStatus("main", "bash: echo hi\n  [task-1] write_file x (ok)", "line1\r\nline2", false)
	got := out.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "echo hi⏎") || !strings.Contains(got, "line1⏎line2") {
		t.Fatalf("status line = %q, want one line with ⏎ for each break", got)
	}
}

// replayTerminal applies the cursor-up, erase and line moves the status zone
// uses and returns the screen lines, colors stripped.
func replayTerminal(raw string) []string {
	raw = cursorVisibility.ReplaceAllString(sgr.ReplaceAllString(raw, ""), "")
	lines := []string{""}
	row, col := 0, 0
	put := func(r rune) {
		line := []rune(lines[row])
		for len(line) < col {
			line = append(line, ' ')
		}
		if col < len(line) {
			line[col] = r
		} else {
			line = append(line, r)
		}
		lines[row] = string(line)
		col++
	}
	rs := []rune(raw)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\x1b' && i+1 < len(rs) && rs[i+1] == '[':
			j := i + 2
			for j < len(rs) && (rs[j] >= '0' && rs[j] <= '9' || rs[j] == ';') {
				j++
			}
			n, _ := strconv.Atoi(string(rs[i+2 : j]))
			switch rs[j] {
			case 'A':
				row = max(0, row-max(1, n))
			case 'J':
				lines[row] = string([]rune(lines[row])[:min(col, len([]rune(lines[row])))])
				lines = lines[:row+1]
			case 'K':
				lines[row] = ""
			}
			i = j
		case r == '\r':
			col = 0
		case r == '\n':
			row++
			col = 0
			if row == len(lines) {
				lines = append(lines, "")
			}
		default:
			put(r)
		}
	}
	return lines
}

func TestActivityStatusZoneShowsPetAndProgressThenLeavesNoTrace(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(false)), true, func() int { return 80 })
	pet := NewAxolotlPet(NewStyles(false))
	a.AttachPet(pet)
	var nowMu sync.Mutex
	now := time.Unix(1000, 0)
	a.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	advance := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }
	screen := func() string { return strings.Join(replayTerminal(out.String()), "\n") }
	zone := func() (caption string, rows int) {
		lines := replayTerminal(out.String())
		var zone []string
		for _, l := range lines {
			if strings.TrimRight(l, " ") != "" && len([]rune(l)) >= 70 {
				zone = append(zone, l)
			}
		}
		return strings.Join(zone, "\n"), len(zone)
	}

	a.Thinking(1)
	if cap, rows := zone(); rows != 3 || !strings.Contains(cap, "Thinking…") || !strings.Contains(cap, "0s") {
		t.Fatalf("thinking zone (%d rows):\n%s", rows, screen())
	}
	if !strings.HasPrefix(pet.frameName(), "thinking") {
		t.Errorf("pet pose while thinking = %q", pet.frameName())
	}

	advance(4 * time.Second)
	bash := ToolCall{Agent: "main", Label: "bash: go test ./...", Step: 1, Index: 0, Count: 1}
	a.Start(bash)
	release := a.hold() // an approval prompt is open for 10s
	advance(10 * time.Second)
	release()
	advance(2 * time.Second)
	a.mu.Lock()
	a.clearLocked()
	a.drawLocked()
	a.mu.Unlock()
	if cap, _ := zone(); !strings.Contains(cap, "bash go test ./... (2s)") || !strings.Contains(cap, "16s") {
		t.Fatalf("tool zone should time the tool without the approval wait and the turn with it:\n%s", screen())
	}
	if !strings.HasPrefix(pet.frameName(), "typing") {
		t.Errorf("pet pose while a tool runs = %q", pet.frameName())
	}

	a.Done(bash, "exit 0", false)
	a.Thinking(2)
	if cap, _ := zone(); !strings.Contains(cap, "Thinking…") || !strings.Contains(cap, "step 2") || !strings.Contains(cap, "1 tool done") {
		t.Fatalf("second step zone:\n%s", screen())
	}

	a.Streaming()
	_, _ = out.Write([]byte("answer\n"))
	a.Finish()
	if got, want := screen(), "  ✓ bash go test ./... (exit 0)\nanswer\n"; got != want {
		t.Fatalf("scrollback = %q, want %q (no status zone remnants)", got, want)
	}
	if got := pet.frameName(); strings.HasPrefix(got, "thinking") || strings.HasPrefix(got, "typing") {
		t.Errorf("pet still busy after the turn: %q", got)
	}
}

func TestActivityDetailReplacesRunningLabelUntilDone(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 80 })
	start := time.Unix(1000, 0)
	var nowMu sync.Mutex
	now := start
	a.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	call := ToolCall{Agent: "main", Label: "semantic_search: retry", Step: 1, Index: 0, Count: 1}
	a.Start(call)
	nowMu.Lock()
	now = now.Add(4 * time.Second)
	nowMu.Unlock()
	a.Detail("semantic_search: indexing 312/1600 files")
	a.hold()() // redraw now instead of waiting for the next spinner frame
	if got := screenText(out.String()); !strings.Contains(got, "semantic_search: indexing 312/1600 files (4s)") {
		t.Fatalf("status zone = %q, want the indexing detail with the timer", got)
	}

	a.Done(call, "3 results", false)
	a.Start(ToolCall{Agent: "main", Label: "read_file a.go", Step: 2, Index: 0, Count: 1})
	if got := screenText(out.String()); strings.Contains(got, "indexing") || !strings.Contains(got, "read_file a.go") {
		t.Fatalf("detail outlived its call: %q", got)
	}
	a.Finish()
}

// writeLog records each write separately.
type writeLog struct {
	mu     sync.Mutex
	writes []string
}

func (w *writeLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, string(p))
	return len(p), nil
}

func TestActivitySpinnerFrameIsOneWrite(t *testing.T) {
	t.Parallel()

	var out writeLog
	a := NewActivity(NewRenderer(&out, NewStyles(false)), true, func() int { return 40 })
	a.Thinking(1)
	defer a.Finish()
	deadline := time.Now().Add(2 * time.Second)
	for {
		out.mu.Lock()
		var tick string
		for _, w := range out.writes {
			if strings.Contains(w, "\r\x1b[2K") && strings.Contains(w, "Thinking") {
				tick = w
			}
		}
		n := len(out.writes)
		out.mu.Unlock()
		if tick != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no spinner frame that clears and draws in one write among %d writes", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
