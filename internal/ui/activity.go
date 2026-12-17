package ui

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rivo/uniseg"

	"github.com/SangTran-127/kode/internal/crash"
)

// ToolCall identifies one tool call for Activity. Index is the call's position
// among the Count calls its agent made in Step.
type ToolCall struct {
	Agent string
	Label string
	Step  int
	Index int
	Count int
}

const spinnerFrames = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"

const spinnerInterval = 100 * time.Millisecond

// Activity is the single writer for progress output during a turn. While the
// model works or tools run it keeps a transient status zone at the bottom: a
// spinner line saying what is happening and for how long, with the pet beside
// it on a wide enough terminal. It is hidden while the reply streams, since
// the text itself shows progress. Each finished call becomes a done line,
// printed in call order within its agent's step. The Prompter holds the same
// lock for as long as an approval prompt is open, so no status line or spinner
// frame lands inside a prompt, and that wait does not count as tool time.
type Activity struct {
	r       *Renderer
	animate bool
	width   func() int
	now     func() time.Time
	pet     *Pet

	mu        sync.Mutex
	running   map[callKey]runningCall
	steps     map[stepKey]*stepLines
	phase     activityPhase
	turnStart time.Time
	step      int
	toolsDone int
	detail    string        // replaces the running label while set (Detail)
	shownRows int           // rows of the status zone on screen
	stop      chan struct{} // non-nil while the ticker runs
	frame     int
}

// activityPhase is what the turn is doing, for the status zone.
type activityPhase uint8

const (
	phaseIdle      activityPhase = iota // no turn
	phaseThinking                       // waiting for the model
	phaseStreaming                      // the reply is being printed
	phaseTools                          // tools are running
)

type stepKey struct {
	agent string
	step  int
}

type callKey struct {
	stepKey
	index int
}

type runningCall struct {
	label   string
	started time.Time
}

type stepLines struct {
	next, count int
	done        map[int]string
}

// NewActivity writes through r. animate turns the spinner line on; pass false
// when the output is not a terminal or colors are off. width reports the
// terminal width (nil means 80 columns).
func NewActivity(r *Renderer, animate bool, width func() int) *Activity {
	return &Activity{
		r:       r,
		animate: animate,
		width:   width,
		now:     time.Now,
		running: map[callKey]runningCall{},
		steps:   map[stepKey]*stepLines{},
	}
}

// AttachPet shows p beside the status line. A nil pet shows the line alone.
func (a *Activity) AttachPet(p *Pet) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pet = p
}

// Thinking marks the model as working on step; the first call of a turn
// starts the turn clock.
func (a *Activity) Thinking(step int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beginLocked()
	a.step = max(a.step, step)
	a.setPhaseLocked(phaseThinking)
	a.clearLocked()
	a.drawLocked()
}

// Streaming hides the status zone while the reply is printed. Call it before
// writing each delta; only the first one of a step does anything.
func (a *Activity) Streaming() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase == phaseStreaming {
		return
	}
	a.beginLocked()
	a.clearLocked()
	a.setPhaseLocked(phaseStreaming)
}

// Start marks c as running.
func (a *Activity) Start(c ToolCall) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beginLocked()
	key := callKey{stepKey{c.Agent, c.Step}, c.Index}
	a.running[key] = runningCall{label: toolLabel(c.Agent, c.Label), started: a.now()}
	a.setPhaseLocked(phaseTools)
	a.clearLocked()
	a.drawLocked()
}

// beginLocked starts the turn clock if no turn is in progress.
func (a *Activity) beginLocked() {
	if a.phase == phaseIdle {
		a.turnStart, a.step, a.toolsDone = a.now(), 1, 0
	}
}

// setPhaseLocked switches phase, the pet's pose and the spinner ticker.
func (a *Activity) setPhaseLocked(ph activityPhase) {
	a.phase = ph
	if a.pet != nil {
		switch ph {
		case phaseThinking:
			a.pet.SetState("thinking")
		case phaseStreaming, phaseTools:
			a.pet.SetState("typing")
		default:
			a.pet.SetState("")
		}
	}
	animated := ph == phaseThinking || ph == phaseTools
	switch {
	case animated && a.animate && a.stop == nil:
		a.stop = make(chan struct{})
		go a.tick(a.stop)
	case !animated && a.stop != nil:
		close(a.stop)
		a.stop = nil
	}
}

// Detail shows text, such as indexing progress, in place of the running
// tools' label until the next call finishes. It only stores the text; the
// spinner shows it on its next frame, so frequent calls stay cheap.
func (a *Activity) Detail(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.detail = text
}

// Done records c's result and prints every done line whose earlier calls in
// the same step have finished too.
func (a *Activity) Done(c ToolCall, result string, isError bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sk := stepKey{c.Agent, c.Step}
	delete(a.running, callKey{sk, c.Index})
	a.toolsDone++
	a.detail = ""

	st := a.steps[sk]
	if st == nil {
		st = &stepLines{count: c.Count, done: map[int]string{}}
		a.steps[sk] = st
	}
	st.done[c.Index] = a.r.toolStatusLine(c.Agent, c.Label, result, isError)
	var ready []string
	for line, ok := st.done[st.next]; ok; line, ok = st.done[st.next] {
		ready = append(ready, line)
		delete(st.done, st.next)
		st.next++
	}
	if st.next >= st.count {
		delete(a.steps, sk)
	}

	a.clearLocked()
	if len(ready) > 0 {
		markBlock(a.r.statusOut(), true)
	}
	for _, line := range ready {
		_, _ = io.WriteString(a.r.out, line)
	}
	a.afterChangeLocked()
}

// Info prints a dim notice between status lines, laid out like Renderer.Info.
func (a *Activity) Info(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearLocked()
	if strings.TrimSpace(text) != "" {
		markBlock(a.r.statusOut(), false)
	}
	_, _ = io.WriteString(a.r.out, a.r.notice(text, a.r.styles.Dim))
	a.drawLocked()
}

// Finish ends a turn: it clears the spinner line and prints done lines still
// waiting on a call that never finished (an error or a rejection stopped it).
func (a *Activity) Finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearLocked()
	keys := make([]stepKey, 0, len(a.steps))
	for k := range a.steps {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y stepKey) int {
		return cmp.Or(cmp.Compare(x.agent, y.agent), cmp.Compare(x.step, y.step))
	})
	for _, k := range keys {
		done := a.steps[k].done
		idx := make([]int, 0, len(done))
		for i := range done {
			idx = append(idx, i)
		}
		slices.Sort(idx)
		for _, i := range idx {
			_, _ = io.WriteString(a.r.out, done[i])
		}
	}
	clear(a.steps)
	clear(a.running)
	a.detail = ""
	a.setPhaseLocked(phaseIdle)
}

// hold takes the output lock and clears the status zone; the returned func
// redraws it and releases the lock. Time spent holding (an approval prompt) is
// not counted as tool time. A nil Activity holds nothing.
func (a *Activity) hold() func() {
	if a == nil {
		return func() {}
	}
	a.mu.Lock()
	a.clearLocked()
	heldAt := a.now()
	return func() {
		waited := a.now().Sub(heldAt)
		for k, rc := range a.running {
			rc.started = rc.started.Add(waited)
			a.running[k] = rc
		}
		a.drawLocked()
		a.mu.Unlock()
	}
}

// afterChangeLocked goes back to thinking once the last tool finished (the
// loop sends the results to the model next), then redraws.
func (a *Activity) afterChangeLocked() {
	if len(a.running) == 0 && a.phase == phaseTools {
		a.setPhaseLocked(phaseThinking)
	}
	a.drawLocked()
}

// tick advances the spinner until stop closes. Comparing stop with a.stop under
// the lock keeps a late tick from drawing after the ticker was stopped.
func (a *Activity) tick(stop chan struct{}) {
	defer crash.Recover()
	t := time.NewTicker(spinnerInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			a.mu.Lock()
			if a.stop != stop {
				a.mu.Unlock()
				return
			}
			a.frame++
			// One write for both, so no frame shows the zone cleared.
			frame := a.clearSeqLocked()
			next, rows := a.drawSeqLocked()
			if frame = append(frame, next...); len(frame) > 0 {
				writeLive(a.r.statusOut(), frame, rows)
			}
			a.mu.Unlock()
		}
	}
}

// clearLocked erases the status zone and shows the cursor again; drawLocked
// hides it so it does not blink beside the pet.
func (a *Activity) clearLocked() {
	if b := a.clearSeqLocked(); b != nil {
		writeLive(a.r.statusOut(), b, 0)
	}
}

// clearSeqLocked returns the bytes that erase the status zone, nil when it
// is not shown, and marks it gone.
func (a *Activity) clearSeqLocked() []byte {
	var b []byte
	switch {
	case a.shownRows > 1:
		b = fmt.Appendf(nil, "\x1b[%dA\r\x1b[J%s", a.shownRows-1, showCursor)
	case a.shownRows == 1:
		b = []byte("\r\x1b[2K" + showCursor)
	}
	a.shownRows = 0
	return b
}

const (
	hideCursor = "\x1b[?25l"
	showCursor = "\x1b[?25h"
)

// drawLocked draws the status zone: a spinner, what is happening (the running
// call's label, a count when several run, or "Thinking…"), and dim progress:
// time since the turn began, the step and the tools finished so far. On a wide
// terminal the pet sits at the right, with the line beside its middle row.
func (a *Activity) drawLocked() {
	if b, rows := a.drawSeqLocked(); rows > 0 {
		writeLive(a.r.statusOut(), b, rows)
	}
}

// drawSeqLocked returns the frame of the status zone and its rows (0 and nil
// when nothing is to be drawn), and marks it shown.
func (a *Activity) drawSeqLocked() ([]byte, int) {
	if !a.animate || a.shownRows > 0 || (a.phase != phaseThinking && a.phase != phaseTools) {
		return nil, 0
	}
	now := a.now()
	text := "Thinking…"
	if a.phase == phaseTools && len(a.running) > 0 {
		var oldest time.Time
		for _, rc := range a.running {
			text = rc.label
			if oldest.IsZero() || rc.started.Before(oldest) {
				oldest = rc.started
			}
		}
		if n := len(a.running); n > 1 {
			text = fmt.Sprintf("running %d tools…", n)
		}
		if a.detail != "" {
			text = a.detail
		}
		if secs := int(now.Sub(oldest).Seconds()); secs >= 1 {
			text += fmt.Sprintf(" (%ds)", secs)
		}
	}
	progress := formatElapsed(now.Sub(a.turnStart))
	if a.step > 1 {
		progress += fmt.Sprintf(" · step %d", a.step)
	}
	if a.toolsDone > 0 {
		progress += fmt.Sprintf(" · %d %s done", a.toolsDone, plural(a.toolsDone, "tool", "tools"))
	}
	frames := []rune(spinnerFrames)
	cols := defaultTermWidth
	if a.width != nil {
		if w := a.width(); w > 0 {
			cols = w
		}
	}

	var petRows []string
	textCols := cols - 1 // one column short of the edge, so a line never wraps
	if a.pet != nil && cols >= petMinCols {
		if petRows = a.pet.visibleRows(); petRows != nil {
			textCols = cols - a.pet.Width() - 3
		}
	}
	head := string(frames[a.frame%len(frames)]) + " " + text
	plain := ellipsize(TermSafe(head+"  "+progress), textCols)
	lineW := uniseg.StringWidth(plain)
	// The label in the accent color, the progress dim.
	label := plain
	if w := uniseg.StringWidth(TermSafe(head)); w < lineW {
		label = truncateCells(plain, w)
	}
	line := a.r.styles.Accent(label) + a.r.styles.Dim(plain[len(label):])
	if len(petRows) == 0 {
		a.shownRows = 1
		return []byte(hideCursor + line), 1
	}
	mid := len(petRows) / 2
	var b strings.Builder
	b.WriteString(hideCursor)
	for i, pr := range petRows {
		if i > 0 {
			b.WriteString("\r\n")
		}
		left := ""
		if i == mid {
			left = line
		}
		pad := cols - 1 - a.pet.Width()
		if i == mid {
			pad -= lineW
		}
		b.WriteString(left + strings.Repeat(" ", max(1, pad)) + pr)
	}
	a.shownRows = len(petRows)
	return []byte(b.String()), len(petRows)
}

// formatElapsed renders d as "4s" or "2m05s".
func formatElapsed(d time.Duration) string {
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
