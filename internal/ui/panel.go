package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// errQuestionWaits closes a panel for a question of an agent, which stands behind it.
var errQuestionWaits = errors.New("a question waits")

// Panel shows lines, which it asks for anew for the size of the terminal, until the user presses
// one of keys or leaves it, with key 0. The end of ctx closes it with the cause. It makes room for
// a question, and is there again after that.
func (p *Prompter) Panel(ctx context.Context, keys string, lines func(cols, rows int) []string) (key rune, err error) {
	if !CanAsk(ctx, p) {
		return 0, nil
	}
	for {
		shown, stop := context.WithCancelCause(ctx)
		go func() {
			defer crash.Recover()
			for {
				select {
				case <-shown.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				if p.asking.any() {
					stop(errQuestionWaits)
				}
			}
		}()
		key, err = p.showPanel(shown, keys, lines)
		cause := context.Cause(shown)
		stop(nil)
		if errors.Is(cause, errQuestionWaits) && ctx.Err() == nil {
			continue
		}
		if ctx.Err() != nil {
			p.editor.stoodBack()
			return 0, context.Cause(ctx)
		}
		return key, err
	}
}

func (a *askingAgents) any() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, n := range a.open {
		if n > 0 {
			return true
		}
	}
	return false
}

func (p *Prompter) showPanel(ctx context.Context, keys string, lines func(cols, rows int) []string) (key rune, err error) {
	ctx, closeList := p.openList(ctx, false)
	defer closeList(&err)
	e := p.editor
	e.lockInput()
	defer e.unlockInput()
	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return 0, err
	}
	defer restore()
	f := &inlineFrame{out: e.out}
	defer f.erase()
	for {
		cols, rows, _ := e.tty.Size()
		cols = drawnCols(cols)
		f.draw(lines(cols, rows), cols)
		ev, err := e.readInputEvent()
		switch {
		case ctx.Err() != nil:
			return 0, ctx.Err()
		case errors.Is(err, io.EOF):
			return 0, nil
		case err != nil:
			return 0, err
		case e.leaves(ev, true):
		case ev.kind == keyEscape, ev.kind == keyCtrlD:
			return 0, nil
		case ev.kind == keyCtrlC:
			return 0, ErrInputInterrupted
		case ev.kind == keyText && !e.isQuiet(): // of a message that the user was typing as it opened
			e.waitForQuiet(e.dialogQuiet)
		case ev.kind == keyText && len(ev.text) == 1 && strings.Contains(keys, strings.ToLower(ev.text)):
			return rune(strings.ToLower(ev.text)[0]), nil
		}
	}
}
