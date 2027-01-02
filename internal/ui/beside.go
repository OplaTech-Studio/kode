package ui

import (
	"io"
	"strings"
)

// Beside prints text as Info does, once the reply that is being printed is whole.
func (a *Activity) Beside(text string) {
	a.printWhole(func() string { return a.r.notice(text, a.r.styles.Dim) })
}

// Answer prints a line that the user sent beside the work and what came of it, as the
// conversation has them and with room around, so that it can be read between the
// rows of the work. lay, where there is one, lays the answer out for a width, as CommandPage has it.
func (a *Activity) Answer(line, answer string, lay func(width int) string, markdown bool) {
	a.printWhole(func() string { return a.besideRows(line, answer, lay, markdown) })
}

// AnswerNow is Answer for the user at the terminal: while a reply is printed, which may take
// minutes, the panel over the input box has the answer until the conversation does. A long one is shown
// from its command line on, as between two turns.
func (a *Activity) AnswerNow(line, answer string, lay func(width int) string) {
	switch from, wait := a.printWhole(func() string { return a.besideRows(line, answer, lay, false) }); {
	case wait && a.input != nil:
		a.input.showAnswer(line, answer)
	case !wait:
		a.r.screen().jumpToBottom()     // also from the page that was asked for before
		a.r.screen().showFrom(from + 1) // behind the blank row
	}
}

func (a *Activity) besideRows(line, answer string, lay func(width int) string, markdown bool) string {
	var b strings.Builder
	b.WriteString("\n")
	a.r.transcriptPrompt(&b, ">", line)
	if markdown {
		b.WriteString("\n")
		a.r.markdown(&b, answer, nil)
	} else {
		b.WriteString(a.r.blockText(func(cols, _ int) string { // and again when the window gets another width
			if lay != nil {
				return a.r.at(cols).commandResult(lay(CommandResultWidth(cols)), true)
			}
			return a.r.at(cols).commandResult(answer, false)
		}))
	}
	b.WriteString("\n")
	return b.String()
}

// printWhole prints rows at once, or after the reply that is being printed, for which they wait. They
// are drawn only then, as the window may have another width.
func (a *Activity) printWhole(rows func() string) (from int, wait bool) {
	a.mu.Lock()
	wait = a.phase == phaseStreaming
	if wait {
		a.beside = append(a.beside, rows)
	}
	a.mu.Unlock()
	if wait {
		return 0, true
	}
	return a.print(rows()), false
}

// printBesideLocked prints what waited for the end of a reply.
func (a *Activity) printBesideLocked() {
	for _, rows := range a.beside {
		a.clearLocked()
		markBlock(a.r.statusOut(), false)
		_, _ = io.WriteString(a.r.out, rows())
	}
	if len(a.beside) > 0 && a.input != nil {
		go a.input.dropAnswer() // it has a lock of its own
	}
	a.beside = nil
}

// Answer prints what the model says to a question that is no turn.
func (r *Renderer) Answer(text string) {
	markBlock(r.rows.w, false)
	var b strings.Builder
	b.WriteString("\n")
	r.markdown(&b, text, nil)
	_, _ = io.WriteString(r.out, b.String())
}

// markdown draws text as the answer of the model. budget is the image data that it may
// draw, nil for that of one answer.
func (r *Renderer) markdown(w io.Writer, text string, budget *int) {
	md := newMarkdownStream(w, r.styles, r.widthFn, r.links, budget)
	md.onImageRows = r.rows.add
	md.keepIn(r.screen())
	_ = md.Write(TermSafe(text))
	_ = md.Flush()
}
