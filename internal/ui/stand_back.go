package ui

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// ErrStoodBack is the error of a list, a line or a view that the user has opened, and in which no
// key was pressed while something else needed the keyboard.
var ErrStoodBack = errors.New("closed without a choice, as kode had to go on")

// ListPatience is how long a list without a key keeps waiting what waits behind it. Who reads it
// has time, and where nobody is the work of a night goes on.
const ListPatience = 30 * time.Second

// viewPatience is that of a view which is read, such as a plan or a diff.
const viewPatience = 3 * time.Minute

// outputLock is the lock of what is printed, which an open question or list has too. It knows
// whether somebody waits for it, as a turn does that has something to show.
type outputLock struct {
	sync.Mutex
	waiting atomic.Int32
}

func (l *outputLock) Lock() {
	if l.TryLock() {
		return
	}
	l.waiting.Add(1)
	l.Mutex.Lock()
	l.waiting.Add(-1)
}

// waits reports whether something waits to be printed.
func (a *Activity) waits() bool { return a != nil && a.mu.waiting.Load() > 0 }

// lockQueue takes the queue of the dialogs. Who waits for it is seen by the list that has it.
func (p *Prompter) lockQueue() {
	p.queued.Add(1)
	p.queueMu.Lock()
	p.queued.Add(-1)
}

// openList takes the queue for a list, a line or a view that the user has opened. closeList gives it
// back, and makes ErrStoodBack of the error when it has stood back. reads is for a view that has more
// to read than to choose.
func (p *Prompter) openList(ctx context.Context, reads bool) (list context.Context, closeList func(err *error)) {
	p.lockQueue()
	hold := p.activity.hold(byNobody)
	list, over := p.standsBack(ctx, reads, false)
	return list, func(err *error) {
		over(err)
		hold()
		p.queueMu.Unlock()
	}
}

// givesWay reports whether what is open is taken away after so long without a key. What somebody is typing
// never is, as it stands nowhere else; only where no terminal shows it any more, which the patience tells,
// it holds up nobody.
func (e *Editor) givesWay(patience, quiet time.Duration, reads bool) bool {
	if patience >= ListPatience {
		if e.typed.Load() {
			return false
		}
		if reads {
			patience = viewPatience
		}
	}
	return quiet >= patience
}

// standsBack returns a context that ends when something waits for the keyboard and no key has come
// for a while. asks is for a question. over has to run once it is not needed any more.
func (p *Prompter) standsBack(ctx context.Context, reads, asks bool) (list context.Context, over func(err *error)) {
	offered := asks && p.editor.onWait != nil
	list, stop := context.WithCancelCause(ctx)
	opened, watched := time.Now(), make(chan struct{})
	go func() {
		defer crash.Recover()
		defer close(watched)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-list.Done():
				return
			case <-tick.C:
			}
			patience, waits := ListPatience, false
			if p.workWaits != nil {
				patience, waits = p.workWaits()
			}
			if offered { // another screen shows it, whether a terminal does or not
				patience = max(patience, ListPatience)
			}
			waits = waits || p.queued.Load() > 0 || p.activity.waits()
			if waits && p.editor.givesWay(patience, min(time.Since(opened), p.editor.sinceKey()), reads) {
				stop(ErrStoodBack)
			}
		}
	}()
	return list, func(err *error) {
		if *err != nil && ctx.Err() == nil && errors.Is(context.Cause(list), ErrStoodBack) {
			*err = ErrStoodBack
			p.editor.stoodBack()
		}
		stop(nil)
		<-watched
	}
}
