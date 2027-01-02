package ui

import (
	"bytes"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// erasesLive takes the status zone away: its last row, or all from some rows up.
var erasesLive = regexp.MustCompile("(?:\x1b\\[(\\d+)A)?\r\x1b\\[(?:2K|J)")

// screenText replays the sequences that erase the status zone the way a terminal
// does, returning what stays in the scrollback.
func screenText(raw string) string {
	raw = cursorVisibility.ReplaceAllString(raw, "")
	out := ""
	for {
		at := erasesLive.FindStringSubmatchIndex(raw)
		if at == nil {
			return strings.ReplaceAll(out+raw, "\r\n", "\n")
		}
		out += raw[:at[0]]
		up := 0
		if at[2] >= 0 {
			up, _ = strconv.Atoi(raw[at[2]:at[3]])
		}
		for range up {
			out = out[:strings.LastIndex(out, "\n")]
		}
		out, raw = out[:strings.LastIndex(out, "\n")+1], raw[at[1]:]
	}
}

func TestActivityPrintsDoneLinesInCallOrder(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), false, nil)
	call := func(agent string, step, idx, count int) ToolCall {
		return ToolCall{Agent: agent, Label: "read_file " + agent + "-" + string(rune('0'+idx)) + ".go", Step: step, Index: idx, Count: count}
	}

	a.Done(call("main", 1, 2, 3), "", false)
	if out.Len() != 0 {
		t.Fatalf("call 2 printed before calls 0 and 1:\n%s", out.String())
	}
	a.Done(call("task-1", 1, 0, 1), "", false) // another agent's step is independent
	a.Done(call("main", 1, 0, 3), "", false)
	a.Done(call("main", 1, 1, 3), "", false)

	want := "⏺ task-1 · Read(task-1-0.go)\n\n⏺ Read(main-0.go)\n\n⏺ Read(main-1.go)\n\n⏺ Read(main-2.go)\n"
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}

	// A call that never finishes (an error ended the step) must not swallow
	// the lines after it: Finish prints them.
	out.Reset()
	a.Done(call("main", 2, 1, 2), "", false)
	a.Finish()
	if out.String() != "\n⏺ Read(main-1.go)\n" {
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
	if got := screenText(out.String()); !strings.Contains(got, "Bash(go test ./...)") || strings.Contains(got, "(0s)") {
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

	want := "  note between lines\n⏺ Bash(go test ./...)\n  ⎿  exit 0 (3.0s)\n\n⏺ task-1 · Read(a.go)\n  ⎿  Done\n"
	got := screenText(out.String())
	if got != want {
		t.Fatalf("scrollback = %q, want %q (no spinner remnants)", got, want)
	}
}

// An address can be copied and clicked however narrow the terminal is.
func TestActivityAddressIsOneLine(t *testing.T) {
	t.Parallel()
	address := "https://login.example/authorize?state=" + strings.Repeat("a-b", 40)
	for name, links := range map[string]bool{"with links": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			var out lockedBuffer
			r := NewRenderer(&out, NewStyles(true))
			r.SetLinks(LinkOptions{Enabled: links})
			a := NewActivity(r, true, func() int { return 40 })
			a.Address("Open this address:", address)
			a.Address("Not this one:", "https://login.example/\x1b[2J")
			want := "\n" + address + "\n"
			if links {
				want = "\n" + osc8Open(address) + address + osc8Close + "\n"
			}
			got := out.String()
			if !strings.Contains(got, "Open this address:") || !strings.Contains(got, want) || !strings.Contains(got, "\nhttps://login.example/\\x1b[2J\n") {
				t.Errorf("printed %q, want it to hold %q", got, want)
			}
		})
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

	release := a.hold("main")
	if got := screenText(out.String()); got != "" {
		t.Fatalf("spinner still on screen while a prompt holds the output: %q", got)
	}
	release()
	if got := screenText(out.String()); !strings.Contains(got, "Bash(sleep 5") {
		t.Fatalf("spinner not redrawn after the prompt: %q", got)
	}
	a.Finish()
	if got := screenText(out.String()); got != "" {
		t.Fatalf("Finish left the spinner line: %q", got)
	}
	var nilActivity *Activity
	nilActivity.hold(byNobody)()
}

func TestToolStatusStaysOnOneLine(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	NewRenderer(&out, NewStyles(true)).ToolStatus("main", "bash: echo hi\n  [task-1] write_file x (ok)", "line1\r\nline2", false)
	got := out.String()
	head, result, _ := strings.Cut(got, "\n")
	if strings.Count(got, "\n") != 2 || !strings.Contains(head, "echo hi⏎") || !strings.Contains(result, "line1⏎line2") {
		t.Fatalf("status = %q, want the call and its result on one row each, ⏎ for each break", got)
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
	if text, rows := zone(); rows != 3 || !strings.Contains(text, "Thinking…") || !strings.Contains(text, "0s") {
		t.Fatalf("thinking zone (%d rows):\n%s", rows, screen())
	}
	if !strings.HasPrefix(pet.frameName(), "thinking") {
		t.Errorf("pet pose while thinking = %q", pet.frameName())
	}

	advance(4 * time.Second)
	bash := ToolCall{Agent: "main", Label: "bash: go test ./...", Step: 1, Index: 0, Count: 1}
	a.Start(bash)
	release := a.hold("main") // an approval prompt is open for 10s
	advance(10 * time.Second)
	release()
	advance(2 * time.Second)
	a.mu.Lock()
	a.clearLocked()
	a.drawLocked()
	a.mu.Unlock()
	if text, _ := zone(); !strings.Contains(text, "Bash(go test ./...) (2s)") || !strings.Contains(text, "16s") {
		t.Fatalf("tool zone should time the tool without the approval wait and the turn with it:\n%s", screen())
	}
	if !strings.HasPrefix(pet.frameName(), "typing") {
		t.Errorf("pet pose while a tool runs = %q", pet.frameName())
	}

	a.Done(bash, "exit 0", false)
	a.Thinking(2)
	if text, _ := zone(); !strings.Contains(text, "Thinking…") || !strings.Contains(text, "step 2") || !strings.Contains(text, "1 tool done") {
		t.Fatalf("second step zone:\n%s", screen())
	}

	a.Streaming()
	_, _ = out.Write([]byte("answer\n"))
	a.Finish()
	if got, want := screen(), "⏺ Bash(go test ./...)\n  ⎿  exit 0 (2.0s)\nanswer\n"; got != want {
		t.Fatalf("scrollback = %q, want %q (no status zone remnants)", got, want)
	}
	if got := pet.frameName(); strings.HasPrefix(got, "thinking") || strings.HasPrefix(got, "typing") {
		t.Errorf("pet still busy after the turn: %q", got)
	}
}

// Nothing moved for minutes while the model wrote a long file.
func TestActivityShowsWhatTheModelWrites(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 80 })
	line := func() string { a.mu.Lock(); defer a.mu.Unlock(); _, l, _ := a.zoneLocked(); return l }
	a.Thinking(2)
	a.Streaming()
	for tool, want := range map[string]string{
		"write_file": "Writing a file… 12 KB", "artifact_write": "Writing a document… 12 KB", "bash": "Writing a command… 12 KB",
		"task": "Writing a task for a sub-agent… 12 KB", "mcp__x__y": "Writing a call of mcp__x__y… 12 KB",
	} {
		a.Writing(tool, 12<<10+5)
		if got := line(); !strings.Contains(got, want) || !strings.Contains(got, "step 2") {
			t.Errorf("line = %q, want %q", got, want)
		}
	}
	a.Start(ToolCall{Agent: "main", Label: "write_file a.go", Step: 2, Count: 1})
	if got := line(); strings.Contains(got, "KB") || !strings.Contains(got, "a.go") {
		t.Errorf("line of the call itself = %q", got)
	}
	a.Finish()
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
	a.hold("main")() // redraw now instead of waiting for the next spinner frame
	if got := screenText(out.String()); !strings.Contains(got, "semantic_search: indexing 312/1600 files (4s)") {
		t.Fatalf("status zone = %q, want the indexing detail with the timer", got)
	}

	a.Done(call, "3 results", false)
	a.Start(ToolCall{Agent: "main", Label: "read_file a.go", Step: 2, Index: 0, Count: 1})
	if got := screenText(out.String()); strings.Contains(got, "indexing") || !strings.Contains(got, "Read(a.go)") {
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
	deadline := time.Now().Add(30 * time.Second)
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

// scrollback is what stays on screen of out once its status zone is erased.
func scrollback(out *lockedBuffer) string {
	return strings.Join(replayTerminal(out.String()), "\n")
}

// subagentTurn starts a main-agent task call running sub-agent task-1 on an
// Activity with a fake clock, as a turn with one sub-agent does.
func subagentTurn(t *testing.T, out *lockedBuffer, width int) (*Activity, ToolCall, func(time.Duration)) {
	t.Helper()
	a := NewActivity(NewRenderer(out, NewStyles(true)), true, func() int { return width })
	var nowMu sync.Mutex
	now := time.Unix(1000, 0)
	a.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	advance := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }
	parent := ToolCall{Agent: "main", Label: "task: Inspect memory usage", Step: 1, Index: 0, Count: 1}
	a.Start(parent)
	a.SubagentStart(parent, "task-1", "look", false)
	return a, parent, advance
}

func subTool(a *Activity, step int, label, result string) {
	c := ToolCall{Agent: "task-1", Label: label, Step: step, Index: 0, Count: 1}
	a.Start(c)
	a.Done(c, result, false)
}

// zone is the status zone as drawn now: the sub-agent blocks and the spinner line.
func zone(a *Activity) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	blocks, line, _ := a.zoneLocked()
	return strings.Join(append(blocks, line), "\n")
}

func TestSubagentBlockShowsLatestCallsThenCollapsesToDone(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, parent, advance := subagentTurn(t, &out, 80)
	subTool(a, 1, "bash: free -m", "Done, 0.0s")
	subTool(a, 2, "read_file /proc/meminfo", "/proc/meminfo:1-50")
	if got, want := zone(a), "⠋ Task(Inspect memory usage)\n"+
		"  ⎿  Bash(free -m)\n"+
		"     Read(/proc/meminfo)\n"+
		"     2 tool uses · 0s\n"+
		"⠋ waiting for 1 sub-agent…  0s"; got != want {
		t.Fatalf("block:\n%s\nwant:\n%s", got, want)
	}

	for i, l := range []string{"bash: vm_stat", "grep Swap", "bash: ps -eo pid,rss | head -16"} {
		subTool(a, 3+i, l, "")
	}
	a.SubagentTokens("task-1", 12_400)
	advance(23 * time.Second)
	if got, want := zone(a), "⠋ Task(Inspect memory usage)\n"+
		"  ⎿  Bash(vm_stat)\n"+
		"     Search(Swap)\n"+
		"     Bash(ps -eo pid,rss | head -16)\n"+
		"     +2 more tool uses · 12.4k tokens · 23s\n"+
		"⠋ waiting for 1 sub-agent…  23s"; got != want {
		t.Fatalf("block after five calls:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(scrollback(&out), "⏺") {
		t.Fatalf("a sub-agent's tool call was printed into the transcript:\n%s", scrollback(&out))
	}

	advance(41 * time.Second)
	a.SubagentEnd("task-1", "Memory is fine.", "")
	a.SubagentTokens("task-1", 31_200)
	a.Done(parent, "task-1 (6 steps)", false)
	a.Finish()
	if got, want := scrollback(&out), "⏺ Task(Inspect memory usage)\n  ⎿  Done (5 tool uses · 31.2k tokens · 1m 4s)\n"; got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

func TestParallelSubagentsStackAndFailuresShow(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, first, _ := subagentTurn(t, &out, 80)
	first.Count = 2
	second := ToolCall{Agent: "main", Label: "task: List big processes", Step: 1, Index: 1, Count: 2}
	a.Start(second)
	a.SubagentStart(second, "task-2", "look", false)
	if got := zone(a); strings.Count(got, "⠋ Task(") != 2 || !strings.Contains(got, "waiting for 2 sub-agents…") {
		t.Fatalf("two sub-agents should stack:\n%s", got)
	}

	// The second ends first: its entry waits for the first call's, in call order.
	a.SubagentEnd("task-2", "", "Stopped: an action was declined")
	a.Done(second, "stopped by user", true)
	if got := scrollback(&out); strings.Contains(got, "⏺") {
		t.Fatalf("the second call's entry came before the first's: %q", got)
	}
	// The first never finishes: Ctrl+C ended the turn.
	a.Finish()
	want := "⏺ Task(Inspect memory usage)\n  ⎿  Interrupted (0 tool uses · 0s)\n" +
		"⏺ Task(List big processes)\n  ⎿  Stopped: an action was declined (0 tool uses · 0s)\n"
	if got := scrollback(&out); !strings.Contains(got, "⏺ Task(List big processes)\n  ⎿  Stopped: an action was declined (0 tool uses · 0s)\n") ||
		!strings.Contains(got, "⏺ Task(Inspect memory usage)\n  ⎿  Interrupted (0 tool uses · 0s)\n") {
		t.Fatalf("transcript = %q, want both entries as in %q", got, want)
	}
}

func TestSubagentBlocksFitTheTerminalHeight(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, _, _ := subagentTurn(t, &out, 80)
	a.SetHeight(func() int { return 8 })
	for i := 2; i <= 4; i++ {
		c := ToolCall{Agent: "main", Label: "task: job", Step: 1, Index: i, Count: 5}
		a.Start(c)
		a.SubagentStart(c, "task-"+string(rune('0'+i)), "look", false)
	}
	for i := range 6 {
		subTool(a, i+1, "bash: step", "")
	}
	got := zone(a)
	if rows := strings.Count(got, "\n") + 1; rows > 7 {
		t.Fatalf("%d rows on an 8-row terminal:\n%s", rows, got)
	}
	if !strings.Contains(got, "more sub-agents running") {
		t.Errorf("hidden sub-agents are not counted:\n%s", got)
	}
}

func TestCtrlOExpandsRunningSubagentsAndPrintsTheLastOnes(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, parent, _ := subagentTurn(t, &out, 80)
	labels := []string{"bash: free -m", "read_file /proc/meminfo", "bash: vm_stat", "grep Swap", "bash: ps aux"}
	for i, l := range labels {
		subTool(a, i+1, l, "")
	}
	a.toggleDetails(false)
	expanded := zone(a)
	for _, want := range []string{"Bash(free -m)", "Read(/proc/meminfo)", "Bash(ps aux)", "5 tool uses"} {
		if !strings.Contains(expanded, want) {
			t.Errorf("expanded block misses %q:\n%s", want, expanded)
		}
	}
	a.toggleDetails(false)
	if strings.Contains(zone(a), "Bash(free -m)") {
		t.Errorf("a second ctrl+o should collapse the block:\n%s", zone(a))
	}

	a.SubagentEnd("task-1", "Memory is fine.\nSwap is unused.", "")
	a.Done(parent, "", false)
	a.Finish()
	out.mu.Lock()
	out.buf.Reset()
	out.mu.Unlock()

	// With nothing running, ctrl+o prints every call and the answer.
	a.toggleDetails(false)
	got := scrollback(&out)
	for _, want := range append([]string{"⏺ Task(Inspect memory usage)", "  ⎿  Bash(free -m)", "     Done (5 tool uses · 0s)", "     Memory is fine.", "     Swap is unused."}, "     Search(Swap)") {
		if !strings.Contains(got, want) {
			t.Errorf("details miss %q:\n%s", want, got)
		}
	}
	// Pressed again it has nothing new to print, until the next turn.
	before := scrollback(&out)
	for range 5 {
		if _, note := a.toggleDetails(false); note == "" {
			t.Error("ctrl+o again did not say that nothing is new")
		}
	}
	if after := scrollback(&out); after != before {
		t.Errorf("ctrl+o again printed more:\n%s", strings.TrimPrefix(after, before))
	}
	a.Finish()
	if text, note := a.printOnce(a.detailsText()); text == "" || note != "" {
		t.Errorf("after the next turn the details are %q, %q", text, note)
	}
}

// TestKeysWithNothingToShowLeaveNothingBehind: ctrl+o and ctrl+t pressed again
// and again with nothing to show print no line, and say so under the box.
func TestKeysWithNothingToShowLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ keys, note string }{
		"ctrl+o": {strings.Repeat("\x0f", 8), "no thinking and no sub-agent in this session yet"},
		"ctrl+t": {strings.Repeat("\x14", 8), "no todos in this session"},
	} {
		var term lockedBuffer
		ed := NewEditor(EditorOptions{In: strings.NewReader(tc.keys + "hi\r"), Out: &term, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
		NewPrompter(PrompterOptions{Editor: ed, Activity: NewActivity(NewRenderer(&term, NewStyles(true)), false, func() int { return 80 })})
		if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "hi" {
			t.Fatalf("%s: ReadLine = (%q, %v)", name, line, err)
		}
		if !strings.Contains(term.String(), tc.note) {
			t.Errorf("%s: the note never showed", name)
		}
		if left := replayTerminal(term.String()); left[0] != "> hi" || strings.Contains(strings.Join(left, "\n"), tc.note) {
			t.Errorf("%s: this is left on the screen:\n%s", name, strings.Join(left, "\n"))
		}
	}
}

func TestCtrlOAtTheClassicPromptPrintsDetailsAboveTheBox(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, parent, _ := subagentTurn(t, &out, 80)
	subTool(a, 1, "bash: free -m", "")
	a.SubagentEnd("task-1", "Memory is fine.", "")
	a.Done(parent, "", false)
	a.Finish()

	var term lockedBuffer
	ed := NewEditor(EditorOptions{In: strings.NewReader("\x0fhi\r"), Out: &term, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	NewPrompter(PrompterOptions{Editor: ed, Activity: a})
	line, err := ed.ReadLine(t.Context(), "> ")
	if err != nil || line != "hi" {
		t.Fatalf("ReadLine = (%q, %v)", line, err)
	}
	screen := strings.Join(replayTerminal(term.String()), "\n")
	details := strings.Index(screen, "  ⎿  Bash(free -m)")
	if details < 0 || !strings.Contains(screen, "     Memory is fine.") || strings.Index(screen, "> hi") < details {
		t.Fatalf("details should print above the input box:\n%s", screen)
	}
}

func TestSubagentBlockAndDoneShowTheRunningTokenTotal(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, parent, _ := subagentTurn(t, &out, 80)
	// The agent reports the sub-agent's running total after each request.
	for _, total := range []int{10_100, 22_200, 37_300} {
		a.SubagentTokens("task-1", total)
	}
	if got := zone(a); !strings.Contains(got, "0 tool uses · 37.3k tokens · 0s") {
		t.Fatalf("block does not show the running total:\n%s", got)
	}
	a.SubagentEnd("task-1", "done", "")
	a.SubagentTokens("task-1", 37_300)
	a.Done(parent, "task-1 (3 steps)", false)
	a.Finish()
	if got := scrollback(&out); !strings.Contains(got, "Done (0 tool uses · 37.3k tokens · 0s)") {
		t.Fatalf("done entry does not show the running total: %q", got)
	}
}

// A notice can come from a goroutine while the user types at a classic prompt.
func TestNoticePrintsAboveTheOpenInputBox(t *testing.T) {
	t.Parallel()
	inR, inW := io.Pipe()
	var term lockedBuffer
	styles := NewStyles(true)
	a := NewActivity(NewRenderer(&term, styles), false, func() int { return 80 })
	ed := NewEditor(EditorOptions{In: inR, Out: &term, Styles: styles, Terminal: screenTTY{80, 24}})
	NewPrompter(PrompterOptions{Editor: ed, Activity: a})
	read := make(chan string, 1)
	go func() {
		line, _ := ed.ReadLine(t.Context(), "> ")
		read <- line
	}()
	typed := func(s, shown string) {
		_, _ = io.WriteString(inW, s)
		for range 1000 {
			if strings.Contains(term.String(), shown) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("%q never showed:\n%s", shown, term.String())
	}
	typed("half a mess", "half a mess")
	a.Info("task-1 is done")
	typed("age", "half a message")
	rows := replayTerminal(term.String())
	i := slices.IndexFunc(rows, func(r string) bool { return strings.Contains(r, "task-1 is done") })
	if i < 0 || strings.TrimSpace(rows[i]) != "task-1 is done" || i+3 >= len(rows) || rows[i+1] != "" || !strings.HasPrefix(rows[i+2], "──") || rows[i+3] != "> half a message" {
		t.Errorf("screen:\n%s", strings.Join(rows, "\n"))
	}
	if got := strings.Count(strings.Join(rows, "\n"), "half a mess"); got != 1 {
		t.Errorf("the input shows %d times:\n%s", got, strings.Join(rows, "\n"))
	}
	typed("\r", "\r\n")
	if line := <-read; line != "half a message" {
		t.Errorf("read %q", line)
	}
	a.Info("later")
	if !strings.HasSuffix(term.String(), "  later\n") {
		t.Errorf("without a box: %q", term.String())
	}
}

// A tool that forgets to look would open a dialog in the middle of what the
// user types, so no question gets through.
func TestWorkWithoutTheUserOpensNoDialog(t *testing.T) {
	t.Parallel()
	var term lockedBuffer
	ed := NewEditor(EditorOptions{In: strings.NewReader(strings.Repeat("y\r", 20)), Out: &term, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	p := NewPrompter(PrompterOptions{Editor: ed})
	ctx := WithoutUser(t.Context())
	yes := map[string]bool{}
	edit, _ := p.ApproveEdit(ctx, EditPrompt{Path: "a.txt"})
	yes["edit"] = edit.Approved
	shell, _ := p.ApproveShell(ctx, ShellPrompt{Command: "ls"})
	yes["shell"] = shell.Approved
	read, _ := p.ApproveExternalRead(ctx, ExternalReadPrompt{TargetPath: "/etc/hosts"})
	yes["read"] = read != ReadDenied
	web, _ := p.ApproveWeb(ctx, WebPrompt{Domain: "example.com"})
	yes["web"] = web.Approved
	mcp, _ := p.ApproveMCPTool(ctx, MCPToolPrompt{Server: "s", Tool: "t"})
	yes["mcp"] = mcp.Approved
	start, _ := p.ApproveDebugStart(ctx, DebugStartPrompt{Target: "t"})
	yes["debug start"] = start.Approved
	eval, _ := p.ApproveDebugEval(ctx, DebugEvalPrompt{Expression: "f()"})
	yes["debug eval"] = eval.Approved
	yes["confirm"], _ = p.Confirm(ctx, "Sure?")
	yes["hooks"], _ = p.ApproveProjectHooks(ctx, ProjectHooksPrompt{})
	asked, _ := p.AskUser(ctx, AskPrompt{Questions: []AskQuestion{{Question: "Which?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}})
	yes["ask"] = !asked.Cancelled
	for what, got := range yes {
		if got {
			t.Errorf("%s was approved by nobody", what)
		}
	}
	if term.String() != "" {
		t.Errorf("the terminal shows %q", term.String())
	}
	if ok, err := p.Confirm(t.Context(), "Sure?"); err != nil || !ok || !strings.Contains(term.String(), "Sure?") {
		t.Errorf("with the user: %v, %v", ok, err)
	}
	if CanAsk(ctx, p) || CanAsk(t.Context(), nil) || !CanAsk(t.Context(), p) {
		t.Error("CanAsk is wrong about who can be asked")
	}
}

// While the model is asked again the line says so, until the next answer.
func TestActivityShowsADetailWhileTheModelIsAsked(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 80 })
	line := func() string { a.mu.Lock(); defer a.mu.Unlock(); _, l, _ := a.zoneLocked(); return l }
	a.Thinking(2)
	a.Detail("HTTP 502 · retrying in 4s (5/10)")
	if got := line(); !strings.Contains(got, "HTTP 502 · retrying in 4s (5/10)") || strings.Contains(got, "Thinking") || !strings.Contains(got, "step 2") {
		t.Errorf("line = %q", got)
	}
	a.Thinking(3)
	if got := line(); !strings.Contains(got, "Thinking…") || strings.Contains(got, "retrying") {
		t.Errorf("line of the next step = %q", got)
	}
	a.Finish()
}

// While the user is asked nobody works, but for those behind a list that they have opened themselves.
func TestTheTimeThatTheUserIsAsked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := NewActivity(NewRenderer(io.Discard, NewStyles(true)), true, func() int { return 80 })
		defer a.Finish()
		a.Thinking(1)
		for asker, long := range map[string]time.Duration{"main": time.Minute, byNobody: time.Hour, "scout": time.Second} {
			over := a.hold(asker)
			time.Sleep(long)
			over()
		}
		if got := a.Waited(); got != time.Minute {
			t.Errorf("it has waited for %s", got)
		}
	})
}

// A provider that says nothing is not a model that thinks.
func TestActivityTellsASilentProvider(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 80 })
		defer a.Finish()
		shows := func(want string) {
			t.Helper()
			a.mu.Lock()
			defer a.mu.Unlock()
			if _, line, _ := a.zoneLocked(); !strings.Contains(line, want) {
				t.Errorf("line = %q, want %q", line, want)
			}
		}
		a.Thinking(1)
		time.Sleep(19 * time.Second)
		shows("Thinking…")
		time.Sleep(23 * time.Second)
		shows("no word from the provider for 42s\r\n  ctrl+c to stop")
		a.Heard()
		shows("Thinking…")
		time.Sleep(30 * time.Second)
		a.Thinking(2) // asked for the next step
		shows("Thinking…")
	})
}

// Under a command stand the last lines that it printed, and ctrl+o shows the rest.
func TestTheEndOfWhatACommandPrintedIsShown(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), false, func() int { return 60 })
	call := func(printed string, isError bool) string {
		before := len(out.String())
		c := ToolCall{Label: "bash: go test ./...", Step: 1, Count: 1}
		a.Start(c)
		c.Printed = printed
		a.Done(c, "Done, 0.1s", isError)
		return out.String()[before:]
	}
	if got := call("ok a\n\nok b\nFAIL c\tone\nexit \x1b[31mred\n", false); !strings.HasSuffix(got, "\n     … 1 line before (ctrl+o to show)\n     ok b\n     FAIL c    one\n     exit \\x1b[31mred\n") {
		t.Errorf("five lines: %q", got)
	}
	if got := call("curl: (6) Could not resolve host: example.com", false); !strings.HasSuffix(got, "\n     curl: (6) Could not resolve host: example.com\n") || strings.Contains(got, "ctrl+o") {
		t.Errorf("one line: %q", got)
	}
	if got := call("", false); strings.Count(got, "\n") > 3 {
		t.Errorf("no output: %q", got)
	}
	if text := a.detailsText(); !strings.Contains(text, "  Bash(go test ./...)\n    ok a\n") {
		t.Errorf("ctrl+o shows %q", text)
	}
	const reason = "python3: can't open file '/work/a/long/way/down/khong-co.py': [Errno 2] No such file or directory"
	if got := call(reason, true); !strings.Contains(strings.Join(strings.Fields(got), " "), reason) || strings.Contains(got, "ctrl+o") {
		t.Errorf("why a command failed: %q", got)
	}
	if got := call(strings.Repeat("very long ", 100), false); strings.Count(got, "\n") > 12 || !strings.Contains(got, "… long lines are cut (ctrl+o to show)") {
		t.Errorf("a line of many rows: %q", got)
	}
	if text := strings.Join(strings.Fields(a.detailsText()), " "); strings.Count(text, "very long") != 100 || strings.Index(text, "very long") > strings.Index(text, "ok a") {
		t.Errorf("the latest is not first or not whole in %q", text)
	}
}
