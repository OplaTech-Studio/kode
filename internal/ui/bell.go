package ui

import "time"

// awayAfter is how long the keyboard rests before the user counts as away.
const awayAfter = 30 * time.Second

// SetBell lets Ring ring.
func (s *Screen) SetBell(on bool) { s.bell.Store(on) }

// Ring calls a user who has not touched the keyboard for a while: the terminal
// makes a sound or a badge of it.
func (e *Editor) Ring() {
	if e == nil || e.screen == nil || !e.screen.bell.Load() {
		return
	}
	if e.now().Sub(time.Unix(0, e.src.last.Load())) >= awayAfter {
		e.screen.signal("\a")
	}
}
