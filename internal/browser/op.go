package browser

// The state of one tool call, which the CDP events that arrive during it add to.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

type activeBrowserOp struct {
	ctx           context.Context
	ac            tools.AgentContext
	toolName      string
	initialDomain string

	promptMu        sync.Mutex
	rejectedDomains map[string]bool

	errMu      sync.Mutex
	blockedErr error // why the page the call asked for was refused
	frameErr   error // why a frame inside it was refused
	unreached  error // why the server of initialDomain could not be reached

	fetches fetchCount
	dialogs atomic.Int32
	// download and file are set when the page began to save a file, or asked for one.
	download, file atomic.Bool
	window         string // the address the page wanted a new window for; stateMu guards it
}

// fetchCount counts in-flight Fetch.requestPaused handlers. A CDP event can
// start one while the tool call waits for the earlier ones, which
// sync.WaitGroup forbids (Add from zero concurrent with Wait).
type fetchCount struct {
	mu   sync.Mutex
	idle sync.Cond
	n    int
}

func (f *fetchCount) add() {
	f.mu.Lock()
	f.n++
	f.mu.Unlock()
}

func (f *fetchCount) done() {
	f.mu.Lock()
	if f.n--; f.n == 0 && f.idle.L != nil {
		f.idle.Broadcast()
	}
	f.mu.Unlock()
}

// wait returns once no handler is in flight.
func (f *fetchCount) wait() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idle.L == nil {
		f.idle.L = &f.mu
	}
	for f.n > 0 {
		f.idle.Wait()
	}
}

// recordBlocked keeps why a document was refused. Only a refused page fails the
// call, and an interrupted prompt, which ends the turn: a refused frame leaves
// the page in place.
func (o *activeBrowserOp) recordBlocked(err error, frame bool) {
	if o == nil || err == nil {
		return
	}
	if _, abort := errors.AsType[*promptAbortError](err); abort {
		frame = false
	}
	o.errMu.Lock()
	defer o.errMu.Unlock()
	kept := &o.blockedErr
	if frame {
		kept = &o.frameErr
	}
	if *kept == nil {
		*kept = err
	}
}

func (o *activeBrowserOp) takeBlocked() error {
	if o == nil {
		return nil
	}
	o.errMu.Lock()
	defer o.errMu.Unlock()
	return o.blockedErr
}
