package slash

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Answer is what the model said at the end of a turn, as the Markdown that it wrote.
// Redacted says that secrets were taken out of it.
type Answer struct {
	Text     string
	Redacted bool
}

// shortCopy is the length up to which /copy shows what it took.
const shortCopy = 40

// handleCopy is /copy: the last answer, or the one that many before the end, goes to the
// clipboard. One with blocks of code asks which of them, or all.
func (r *Router) handleCopy(ctx context.Context, args string) (string, error) {
	if r.opts.CopyText == nil || r.opts.Conversation.Answers == nil {
		return "", errors.New("copying needs a terminal")
	}
	back, which := 1, "the last answer"
	if args = strings.TrimSpace(args); args != "" {
		n, err := strconv.Atoi(args)
		if err != nil || n < 1 {
			return "", errors.New("usage: /copy for the last answer, /copy 2 for the one before it")
		}
		if back = n; n > 1 {
			which = fmt.Sprintf("answer %d from the end", n)
		}
	}
	answers := r.opts.Conversation.Answers()
	switch n := len(answers); {
	case n == 0:
		return "there is no answer to copy yet", nil
	case back > n:
		return "", fmt.Errorf("there %s only %d %s so far", textutil.Plural(n, "is", "are"), n, textutil.Plural(n, "answer", "answers"))
	}
	answer := answers[back-1]
	text := answer.Text
	if blocks := ui.CodeBlocks(text); len(blocks) > 0 && r.canPick() {
		items := []ui.PickItem{{Detail: "all of it", Label: ui.TermSafe(ui.FirstLine(text))}}
		for i, b := range blocks {
			items = append(items, ui.PickItem{Detail: strings.TrimSpace(fmt.Sprintf("code %d %s", i+1, ui.TermSafe(b.Lang))), Label: ui.TermSafe(ui.FirstLine(b.Code))})
		}
		idx, ok, err := r.opts.Picker.Pick(ctx, "What to copy of "+which, items)
		switch {
		case errors.Is(err, ui.ErrInputInterrupted) || err == nil && !ok:
			return "nothing copied", nil
		case err != nil:
			return "", err
		case idx > 0:
			text, which = blocks[idx-1].Code, fmt.Sprintf("code block %d of %s", idx, which)
		}
	}
	sure, err := r.opts.CopyText(text)
	if err != nil {
		return "", fmt.Errorf("not copied: %w; /export writes the conversation to a file", err)
	}
	n := uniseg.GraphemeClusterCount(text)
	said := "copied " + which + ", " + ui.FormatInt(n) + " " + textutil.Plural(n, "character", "characters")
	if n <= shortCopy { // as "Done." after the answer that was meant
		said += " (" + ui.ClipOneLine(text, shortCopy) + ")"
		if back == 1 && len(answers) > 1 {
			said += "; /copy 2 takes the one before"
		}
	}
	if answer.Redacted {
		said += "; known secrets are left out"
	}
	if !sure {
		said += "\nkode has asked the terminal to take it, which not every terminal does. If it is not there: shift and the mouse select it, or /export writes the conversation to a file"
	}
	return said, nil
}
