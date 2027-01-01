package ui

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	asideKept   = 20 // questions that the panel keeps, and that the model sees with the next one
	asideListed = 5  // earlier questions above the one that is shown
	asideRedraw = 100 * time.Millisecond
)

// AsideExchange is a question that the user asked beside the work, and its answer.
type AsideExchange struct{ Question, Answer string }

// AskAside has the model answer a question with the earlier ones known, and hands what
// is written so far to said.
type AskAside func(earlier []AsideExchange, said func(text string)) (answer string, err error)

// asidePanel has the questions asked beside the work. It covers the input box while it
// is open, and nothing of it is in the conversation. The editor's mu guards it.
type asidePanel struct {
	of    string // the conversation that they are about
	items []*asideItem
	shown *asideItem
	note  *asideNote // shown in place of them
	open  bool
	since time.Time // when it opened
	said  string    // in place of the keys, until the next one
	top   int       // the first row of the answer that is shown
	page  int       // how many rows of it are
	rows  int       // and how many it has
}

type asideItem struct {
	AsideExchange
	failed string
	over   bool
	drawn  time.Time
}

// asideNote is a text that the panel shows as it is at the moment.
type asideNote struct {
	title string
	text  func() string // Markdown, or as it is when it is an answer
	// answer is for what a command says while a reply is printed, which the conversation gets
	// once that is whole.
	answer bool
}

// OpenNote shows text under title in the panel, again each second, and returns once the
// panel is closed.
func (e *Editor) OpenNote(title string, text func() string) {
	n := &asideNote{title: title, text: text}
	e.mu.Lock()
	e.aside.note, e.aside.open, e.aside.since, e.aside.top = n, true, e.now(), 0
	e.redrawActiveLocked()
	e.mu.Unlock()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for shown := true; shown; {
		<-tick.C
		e.mu.Lock()
		if shown = e.aside.open && e.aside.note == n; shown {
			e.redrawActiveLocked()
		}
		e.mu.Unlock()
	}
}

// showAnswer shows in the panel what a command says while the conversation has no room for it.
func (e *Editor) showAnswer(line, answer string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.aside.note, e.aside.open, e.aside.since, e.aside.top = &asideNote{title: oneLine(TermSafe(line)), text: func() string { return answer }, answer: true}, true, e.now(), 0
	e.redrawActiveLocked()
}

// dropAnswer closes that panel, as the conversation has the answer now.
func (e *Editor) dropAnswer() {
	defer crash.Recover()
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := &e.aside; p.open && p.note != nil && p.note.answer {
		p.open = false
		e.redrawActiveLocked()
	}
}

// OpenAside shows the panel of the conversation. With a question it has ask answer that,
// and returns once it did.
func (e *Editor) OpenAside(conversation, question string, ask AskAside) {
	e.mu.Lock()
	p := &e.aside
	if p.of != conversation {
		*p = asidePanel{of: conversation}
	}
	p.note, p.since = nil, e.now()
	if question == "" {
		if p.open = p.shown != nil; !p.open && e.active != nil {
			e.active.notice = "/" + AsideCommand + " <question> asks something beside the work"
		}
		e.redrawActiveLocked()
		e.mu.Unlock()
		return
	}
	var earlier []AsideExchange
	for _, it := range p.items {
		if it.Answer != "" && it.over && it.failed == "" {
			earlier = append(earlier, it.AsideExchange)
		}
	}
	it := &asideItem{AsideExchange: AsideExchange{Question: question}}
	p.items = append(p.items, it)
	p.items = p.items[max(0, len(p.items)-asideKept):]
	p.show(it)
	p.open = true
	e.redrawActiveLocked()
	e.mu.Unlock()

	answer, err := ask(earlier, func(text string) { e.asideSaid(it, text) })
	e.mu.Lock()
	defer e.mu.Unlock()
	it.over = true
	if err != nil {
		it.failed = err.Error() // below what came of the answer
	} else {
		it.Answer = answer
	}
	if !p.open && e.active != nil && slices.Contains(p.items, it) {
		e.active.notice = "/" + AsideCommand + " shows the answer to what you asked"
	}
	e.redrawActiveLocked()
}

// asideSaid shows more of an answer that is being written.
func (e *Editor) asideSaid(it *asideItem, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it.Answer += text
	if now := e.now(); e.aside.open && e.aside.shown == it && now.Sub(it.drawn) >= asideRedraw {
		it.drawn = now
		e.redrawActiveLocked()
	}
}

func (p *asidePanel) show(it *asideItem) { p.shown, p.top = it, 0 }

// others reports whether there are other questions than the one that is shown.
func (p *asidePanel) others() bool { return p.note == nil && len(p.items) > 1 }

// step shows the question by places after the shown one, around the ends.
func (p *asidePanel) step(by int) {
	if !p.others() {
		return
	}
	at := slices.Index(p.items, p.shown) + by
	p.show(p.items[(at+len(p.items))%len(p.items)])
}

// forget drops the other questions, once said is that it asks for the key again: nothing
// brings them back.
func (p *asidePanel) forget(said string) {
	if !p.others() {
		return
	}
	n := len(p.items) - 1
	others := fmt.Sprintf("%d other %s", n, textutil.Plural(n, "question", "questions"))
	if p.said = "press ctrl+x again to forget " + others; p.said == said {
		p.items, p.said = []*asideItem{p.shown}, "forgot "+others
	}
}

// asideUnread is how soon after the panel opened a key cannot be about it: it came over what the
// user was typing.
const asideUnread = 500 * time.Millisecond

// asideKeyLocked handles the keys of the open panel and reports whether ev was one. Text
// closes it and goes into the box: the user writes on, and a letter is always text.
func (s *editSession) asideKeyLocked(ev inputEvent) (handled bool) {
	p := &s.editor.aside
	if !p.open || s.transient {
		return false
	}
	said := p.said
	p.said = ""
	switch ev.kind {
	case keyMouse, keyNotice, keyCtrlZ, keyCtrlL:
		return false
	case keyText:
		if ev.text == "" {
			p.said = said
			return ev.ctrl != 0 // the wheel and a resize are not for it
		}
		p.open = false
		if ev.text != " " {
			return false
		}
	case keyPaste, keyImage:
		p.open = false
		return false
	case keyEnter:
		p.open = false
		if len(s.clusters) > 0 && s.editor.now().Sub(p.since) < asideUnread {
			return false // it sends the line that it ends
		}
	case keyEscape, keyCtrlD:
		p.open = false
	case keyCtrlC:
		p.open = false
		if p.note != nil {
			s.redrawLocked(true)
			return false // it ends the turn, or the goal that the page is about
		}
	case keyCtrlY:
		if text := p.text(); text != "" && s.editor.screen != nil {
			go s.editor.screen.copy(text) // it writes to the screen, which has the lock
		}
	case keyCtrlX:
		p.forget(said)
	case keyUp:
		p.top--
	case keyDown:
		p.top++
	case keyPageUp:
		p.top -= p.page
	case keyPageDown:
		p.top += p.page
	case keyHome, keyCtrlHome:
		p.top = 0
	case keyEnd, keyCtrlEnd:
		p.top = p.rows
	case keyShiftLeft, keyShiftTab:
		p.step(-1)
	case keyShiftRight, keyTab:
		p.step(1)
	}
	s.redrawLocked(true)
	return true
}

// text is the Markdown that the panel shows.
func (p *asidePanel) text() string {
	if p.note != nil {
		return p.note.text()
	}
	return p.shown.Answer
}

// drawAsideLocked draws the open panel at the place of the box, on at most two thirds of
// the terminal: the work goes on above it.
func (s *editSession) drawAsideLocked(frame *bytes.Buffer, prefix, width, termRows int) {
	p, st := &s.editor.aside, s.editor.styles
	rule := st.Dim(strings.Repeat("─", max(1, width)))
	head := append([]string{rule}, p.headRows(st, width, max(3, termRows/3))...)
	body := p.answerRows(st, width)
	p.rows, p.page = len(body), max(1, termRows*2/3-len(head)-4)
	p.top = max(0, min(p.top, p.rows-p.page))
	end := min(p.rows, p.top+p.page)

	rows := append(head, "")
	for _, row := range body[p.top:end] {
		rows = append(rows, "  "+row)
	}
	rows = append(rows, "", rule, "  "+st.Dim(p.hint(width-2, end)))
	frame.WriteString(strings.Join(rows, "\r\n"))
	s.queueHits = s.queueHits[:0]
	s.finishFrameLocked(frame, prefix, len(rows)-1, 0, cellPos{row: len(rows) - 1})
}

// headRows are the question that is shown, below the newest ones before it, in at most
// most rows.
func (p *asidePanel) headRows(st Styles, width, most int) []string {
	if p.note != nil {
		return []string{"  " + st.Accent(p.note.title)}
	}
	before := p.items[:max(0, slices.Index(p.items, p.shown))]
	var rows []string
	if n := len(before) - asideListed; n > 0 {
		rows, before = append(rows, "  "+st.Dim(fmt.Sprintf("… %d older", n))), before[n:]
	}
	for _, it := range before {
		rows = append(rows, "  "+st.Dim(ellipsize(TermSafe("/"+AsideCommand+" "+oneLine(it.Question)), max(8, width-2))))
	}
	question := wrapWords(TermSafe(oneLine(p.shown.Question)), max(8, width-len(AsideCommand)-4))
	rows = rows[max(0, len(rows)+min(len(question), most)-most):]
	if len(question) > most {
		question = append(question[:most-1:most-1], "…")
	}
	for i, row := range question {
		lead := "/" + AsideCommand + " "
		if i > 0 {
			lead = strings.Repeat(" ", len(lead))
		}
		rows = append(rows, "  "+st.Accent(lead)+st.Bold(row))
	}
	return rows
}

func (p *asidePanel) answerRows(st Styles, width int) []string {
	it := p.shown
	var rows []string
	if p.note != nil && p.note.answer {
		return strings.Split(WrapPlainWords(TermSafe(strings.TrimRight(p.note.text(), "\n")), max(8, width-2)), "\n")
	}
	if text := p.text(); text != "" {
		noImages := 0 // the terminal draws them over the text around the box
		rows = markdownRows(st, text, width-2, &noImages)
	}
	switch {
	case p.note != nil:
	case it.failed != "":
		if len(rows) > 0 {
			rows = append(rows, "")
		}
		rows = append(rows, styledRows(TermSafe(it.failed), max(8, width-2), st.Warn)...)
	case !it.over && it.Answer == "":
		rows = append(rows, st.Dim("kode is answering…"))
	}
	return rows
}

// hint names the keys that do something now; end is the last row of the answer shown.
func (p *asidePanel) hint(width, end int) string {
	if p.said != "" {
		return ellipsize(p.said, max(1, width))
	}
	const copies, forgets = "ctrl+y copies", "ctrl+x forgets others"
	parts := []string{"esc closes"}
	if p.note != nil || p.shown.Answer != "" {
		parts = append(parts, copies)
	}
	if p.rows > p.page {
		parts = append(parts, fmt.Sprintf("↑/↓ %d-%d of %d", p.top+1, end, p.rows))
	}
	if n := len(p.items); p.others() {
		parts = append(parts, fmt.Sprintf("tab other (%d of %d)", slices.Index(p.items, p.shown)+1, n), forgets)
	}
	if uniseg.StringWidth(fitHint(width, copies, parts...)) >= width { // half a key says nothing
		parts = slices.DeleteFunc(parts, func(p string) bool { return p == forgets })
	}
	return fitHint(width, copies, parts...)
}
