package ui

import (
	"io"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Beside prints text as Info does, once the reply that is being printed is whole.
func (a *Activity) Beside(text string) { a.printWhole(a.r.notice(text, a.r.styles.Dim)) }

// Answer prints a line that the user sent beside the work and what came of it, as the
// conversation has them and with room around, so that it can be read between the
// rows of the work.
func (a *Activity) Answer(line, answer string, markdown bool) {
	a.printWhole(a.besideRows(line, answer, markdown))
}

// AnswerNow is Answer for the user at the terminal: while a reply is printed, which may take
// minutes, the panel over the input box has the answer until the conversation does.
func (a *Activity) AnswerNow(line, answer string) {
	if a.printWhole(a.besideRows(line, answer, false)) && a.input != nil {
		a.input.showAnswer(line, answer)
	}
}

func (a *Activity) besideRows(line, answer string, markdown bool) string {
	var b strings.Builder
	b.WriteString("\n")
	a.r.transcriptPrompt(&b, ">", line)
	if markdown {
		b.WriteString("\n")
		a.r.markdown(&b, answer, nil)
	} else {
		name, _, _ := textutil.SplitCommand(line)
		b.WriteString(a.r.commandResult(answer, name == "recap" || name == "help")) // as CommandPage does
	}
	b.WriteString("\n")
	return b.String()
}

// printWhole prints rows at once, or after the reply that is being printed, for which they wait.
func (a *Activity) printWhole(rows string) (wait bool) {
	a.mu.Lock()
	wait = a.phase == phaseStreaming
	if wait {
		a.beside = append(a.beside, rows)
	}
	a.mu.Unlock()
	if !wait {
		a.print(rows)
	}
	return wait
}

// printBesideLocked prints what waited for the end of a reply.
func (a *Activity) printBesideLocked() {
	for _, rows := range a.beside {
		a.clearLocked()
		markBlock(a.r.statusOut(), false)
		_, _ = io.WriteString(a.r.out, rows)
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
