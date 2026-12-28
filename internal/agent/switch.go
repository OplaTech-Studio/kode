package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// errModelSwitched ends a request that nothing has come of yet, because the user
// has chosen another model for it, or one that takes over from it.
var errModelSwitched = errors.New("the user switched to another model")

// SwitchRouter is optionally implemented by LoopModelRouter to tell when the user
// chooses another main model: the channel is closed then.
type SwitchRouter interface {
	Switched() <-chan struct{}
}

// switchable is the client of spec for a request that ends with errModelSwitched
// when resolve gives another model before any of the answer is there, or when one
// takes over from it now: the request is made again then, with less patience. A
// provider that keeps one waiting is what one switches away from, and its next try
// may be minutes off. An answer that is on its way has been paid for and is let finish.
type switchable struct {
	llm.Client
	router  any
	resolve func() (llm.Client, config.ModelSpec, error)
	spec    config.ModelSpec
}

func (c switchable) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	sr, ok := c.router.(SwitchRouter)
	if !ok {
		return c.Client.StreamChat(ctx, req, onEvent)
	}
	waiting, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var answers atomic.Bool
	switched := sr.Switched() // before the model is looked at: no choice falls in between
	backedUp := func(spec config.ModelSpec) bool {
		return hasFallback(c.router, spec, spec.Vision && hasImages(req.Messages))
	}
	hadBackup := backedUp(c.spec)
	leave := func() {
		if answers.Load() {
			return
		}
		_, next, err := c.resolve()
		if err == nil && (!llm.SameModel(next, c.spec) || !hadBackup && backedUp(next)) {
			cancel(errModelSwitched)
		}
	}
	go func() {
		defer crash.Recover()
		for {
			select {
			case <-waiting.Done():
				return
			case <-switched:
				switched = sr.Switched()
				leave()
			}
		}
	}()
	leave()
	asking, heard := waiting, onEvent
	if onEvent != nil {
		heard = func(ev llm.StreamEvent) error {
			answers.Store(true)
			return onEvent(ev)
		}
	}
	if notice := llm.RetryNoticeFromContext(ctx); notice != nil {
		asking = llm.WithRetryNotice(waiting, func(attempt, most int, delay time.Duration, err error) {
			answers.Store(false) // what came of it was lost
			notice(attempt, most, delay, err)
			leave()
		})
	}
	resp, err := c.Client.StreamChat(asking, req, heard)
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(waiting), errModelSwitched) {
		return resp, errModelSwitched
	}
	return resp, err
}
