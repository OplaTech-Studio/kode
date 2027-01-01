package main

import (
	"context"
	"sync"
)

// heldBack is what the user has decided or commented on while a turn ran, which must not see it:
// it changes the mode or the conversation. It is done before the next line is read, and begins a
// turn by itself when it has something for the model to do.
type heldBack struct {
	ctx   context.Context // of the session
	repl  *repl
	ready chan struct{}

	mu sync.Mutex
	do []func(ctx context.Context) (string, error)
}

// keep has do run once the turn is over, and returns what the user reads meanwhile.
func (h *heldBack) keep(do func(ctx context.Context) (string, error)) string {
	h.mu.Lock()
	h.do = append(h.do, do)
	h.mu.Unlock()
	select {
	case h.ready <- struct{}{}:
	default:
	}
	return "kode gets it when this turn is over"
}

// run does what waits, in its order.
func (h *heldBack) run(ctx context.Context) {
	h.mu.Lock()
	waiting := h.do
	h.do = nil
	h.mu.Unlock()
	for _, do := range waiting {
		said, err := do(ctx)
		if err != nil {
			h.repl.renderer.Error(err.Error())
		} else if said != "" {
			h.repl.renderer.Info(said)
			h.repl.renderer.BlankLine()
		}
	}
}

// Ready and Take make it a source of lines for a prompt that waits already.
func (h *heldBack) Ready() <-chan struct{} { return h.ready }

func (h *heldBack) Take() (line sentLine, ok bool) {
	h.run(h.ctx)
	text := h.repl.pending
	h.repl.pending = ""
	return sentLine{text: text, pending: true}, text != ""
}
