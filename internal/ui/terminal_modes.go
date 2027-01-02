package ui

import "io"

// rawMode switches the terminal to raw mode, with pastes marked as such so no
// reader takes one for typing, and remembers how to undo it, so
// RestoreTerminal can still do so when a panic ends the process.
func (e *Editor) rawMode() (func(), error) {
	restore, err := e.tty.MakeRaw()
	if err != nil {
		return nil, err
	}
	undo := e.untilRestored(restore)
	pasteOn, pasteOff := enablePasteANSI, disablePasteANSI
	if e.screen.Active() {
		pasteOn, pasteOff = "", "" // on until fullscreen ends
	}
	_, _ = io.WriteString(e.out, pasteOn)
	return func() {
		_, _ = io.WriteString(e.out, pasteOff)
		undo()
	}, nil
}

// untilRestored has a panic call restore, and what undoes the modes set before, as long
// as the returned func, which calls restore too, was not.
func (e *Editor) untilRestored(restore func()) (undo func()) {
	e.termMu.Lock()
	defer e.termMu.Unlock()
	before := e.rawRestore
	e.rawRestore = restore
	if before != nil {
		e.rawRestore = func() { restore(); before() }
	}
	return func() {
		e.termMu.Lock()
		e.rawRestore = before
		e.termMu.Unlock()
		restore()
	}
}

// RestoreTerminal undoes what an open prompt set up: modified-key reporting,
// bracketed paste, a hidden cursor and raw mode. It is meant for a panic on
// any goroutine, before the process ends, and takes none of the locks an edit
// holds; with no prompt open it does nothing.
func (e *Editor) RestoreTerminal() {
	e.termMu.Lock()
	restore := e.rawRestore
	e.rawRestore = nil
	e.termMu.Unlock()
	seq := ""
	if restore != nil {
		seq = disableKeysANSI + disablePasteANSI + showCursor
	}
	if e.screen != nil {
		e.screen.restore(seq, restore)
		return
	}
	if restore == nil {
		return
	}
	_, _ = io.WriteString(e.out, seq)
	restore()
}

// noShellNote is what ctrl+z says where nothing could bring kode back with fg.
const noShellNote = "ctrl+z needs a shell to go back to, and there is none"

// suspend stops kode as ctrl+z stops any program, while the box is open, and shows the
// box with what is in it again once the shell continues kode.
func (e *Editor) suspend(st *editSession) {
	if e.screen == nil || !e.screen.canStop() {
		e.tell(noShellNote)
		return
	}
	if e.screen.Active() {
		e.screen.suspend()
		e.restoreReportedKeys()
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	st.abandonLocked()
	st.done = false
	e.termMu.Lock()
	cooked := e.rawRestore
	e.termMu.Unlock()
	_, _ = io.WriteString(e.out, disableKeysANSI+disablePasteANSI)
	raw := func() { /* a terminal that cannot save its mode was not changed */ }
	if sv, ok := e.tty.(stateSaver); ok && cooked != nil {
		if back, err := sv.SaveState(); err == nil {
			raw = back
			cooked()
		}
	}
	e.screen.stop()
	raw()
	_, _ = io.WriteString(e.out, enablePasteANSI)
	e.restoreReportedKeys()
	st.redrawLocked(true)
}
