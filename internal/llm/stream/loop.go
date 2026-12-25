package stream

import (
	"errors"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	loopWindow = 4096           // the end of the text that has to be one repetition
	callWindow = 4 * loopWindow // of the arguments of a call: a file may hold a long rule
	loopPeriod = 512            // the longest passage that counts as repeated
	loopCheck  = 1024           // new text between two looks
)

// errLoops ends a stream whose model repeats itself; Chat answers with what
// came before.
var errLoops = errors.New("the model repeats itself")

// watched is text of an answer that is looked at for repetition as it grows.
type watched struct {
	text      string
	unchecked int
}

// loops reports whether the text has come to repeat itself, and cuts it after
// the first time. Without that a model that is stuck fills the screen until
// its output limit, and later requests carry the text along.
func (w *watched) loops(all string, added, window int) bool {
	if added >= loopCheck { // written before it was sent: there is nothing to stop
		w.unchecked = 0
		return false
	}
	if w.unchecked += added; w.unchecked < loopCheck || len(all) < window {
		return false
	}
	w.unchecked = 0
	start := len(all) - window
	end := all[start:]
	for p := 1; p <= loopPeriod; p++ {
		if end[p:] != end[:window-p] {
			continue
		}
		for start > 0 && all[start-1] == all[start-1+p] {
			start--
		}
		w.text = textutil.TruncateUTF8(all, start+p)
		return true
	}
	return false
}

// checkLoop looks at the text and the reasoning after ev was added to them.
func (r *Reply) checkLoop(ev llm.StreamEvent) error {
	text := r.textLoop.loops(r.text.String(), len(ev.TextDelta), loopWindow)
	reasoning := r.reasoningLoop.loops(r.reasoning.String(), len(ev.ReasoningDelta), loopWindow)
	if !text && !reasoning {
		return nil
	}
	r.FinishReason, r.State = llm.FinishRepeated, nil
	return errLoops
}
