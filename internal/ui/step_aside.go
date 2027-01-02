package ui

import (
	"context"
	"errors"
)

// errStepAside ends the reading of a line because a question needs the input.
// What is in the box comes back with the next line.
var errStepAside = errors.New("a question needs the input")

// ReadLine reads one user submission (single-line or multi-line via bracketed
// paste). Images attached to it are collected with TakeImages. A question of an
// agent that works meanwhile takes the place of the box until it is answered.
func (e *Editor) ReadLine(ctx context.Context, prompt string) (string, error) {
	for {
		wait, stop := context.WithCancelCause(ctx)
		e.mu.Lock()
		e.stepAside = func() { stop(errStepAside) }
		if e.asking > 0 {
			e.stepAside()
		}
		e.mu.Unlock()
		line, err := e.readLine(wait, prompt, false)
		e.mu.Lock()
		e.stepAside = nil
		e.mu.Unlock()
		aside := err != nil && ctx.Err() == nil && errors.Is(context.Cause(wait), errStepAside)
		stop(nil)
		if !aside {
			return line, err
		}
	}
}

// lockInput takes the input for a question or a view. The prompt that waits
// for the user lets go of it.
func (e *Editor) lockInput() {
	e.mu.Lock()
	e.asking++
	if e.stepAside != nil {
		e.stepAside()
	}
	e.mu.Unlock()
	e.takeInput()
}

// unlockInput releases the input and, in fullscreen, hands it to the pump.
func (e *Editor) unlockInput() {
	e.mu.Lock()
	e.asking--
	e.mu.Unlock()
	e.giveInput()
}

// takeInput stops the fullscreen pump and takes the input. pumpMu stays held
// until inputMu is taken, so no new pump can slip in.
func (e *Editor) takeInput() {
	e.pumpMu.Lock()
	e.stopPumpLocked()
	e.inputMu.Lock()
	e.pumpMu.Unlock()
}

func (e *Editor) giveInput() {
	e.inputMu.Unlock()
	e.startPump()
}

// PausePump stops the fullscreen background input reader and keeps it paused
// until ResumePump is called, so keys pressed between two ReadLine calls wait
// for the next prompt instead of being treated as background-turn input.
func (e *Editor) PausePump() {
	if e == nil {
		return
	}
	e.pumpMu.Lock()
	e.pumpPaused = true
	e.stopPumpLocked()
	e.pumpMu.Unlock()
}

// ResumePump allows the fullscreen background input reader to run again
// whenever no prompt or dialog holds the input.
func (e *Editor) ResumePump() {
	if e == nil {
		return
	}
	e.pumpMu.Lock()
	e.pumpPaused = false
	e.pumpMu.Unlock()
	e.startPump()
}
