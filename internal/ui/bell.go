package ui

import (
	"fmt"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	// awayAfter is how long the keyboard rests before the user counts as away.
	awayAfter = 30 * time.Second
	// A terminal takes a progress bar away that it has not heard of for a while,
	// Ghostty after 15 seconds.
	progressEvery = 5 * time.Second
	// maxNoticeCols is about what a notification shows.
	maxNoticeCols = 120
)

// SetBell lets Ring ring.
func (s *Screen) SetBell(on bool) { s.bell.Store(on) }

// SetNotices says what the terminal can show outside of its window: a
// notification of the system, and the progress of a turn in its tab.
func (s *Screen) SetNotices(notify, progress bool) {
	s.notify.Store(notify)
	s.progress.Store(progress)
}

// Ring calls a user who has not touched the keyboard for a while: the terminal
// makes a sound or a badge of it, and shows text where it can.
func (e *Editor) Ring(text string) {
	if e == nil || e.screen == nil || !e.screen.bell.Load() {
		return
	}
	if e.now().Sub(time.Unix(0, e.src.last.Load())) < awayAfter {
		return
	}
	seq := "\a"
	if e.screen.notify.Load() {
		seq += "\x1b]9;" + clipStyled(TermSafe(oneLine(text)), maxNoticeCols) + "\x1b\\"
	}
	e.screen.signal(seq)
}

// progressSeqLocked is the bar of the turn: how much of the checklist is done,
// a bar without an end when there is none, and one that rests while a question
// waits for the user.
func (s *Screen) progressSeqLocked() string {
	done := todoCompletedCount(s.todos)
	switch {
	case !s.turnRunning:
		return "\x1b]9;4;0\x1b\\"
	case s.waiting:
		return "\x1b]9;4;4;100\x1b\\"
	case done > 0 && done < len(s.todos) && !s.todoOld:
		return fmt.Sprintf("\x1b]9;4;1;%d\x1b\\", done*100/len(s.todos))
	}
	return "\x1b]9;4;3\x1b\\"
}

func (s *Screen) sendProgress() {
	if s == nil || !s.progress.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write([]byte(s.progressSeqLocked()))
}

// followTurn keeps the bar in the tab until the turn is over.
func (s *Screen) followTurn(over chan struct{}) {
	defer crash.Recover()
	t := time.NewTicker(progressEvery)
	defer t.Stop()
	for {
		s.sendProgress()
		select {
		case <-over:
			s.sendProgress()
			return
		case <-t.C:
		}
	}
}

// setWaiting says that a question is open, or no more.
func (s *Screen) setWaiting(on bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.waiting = on
	running := s.turnRunning
	s.mu.Unlock()
	if running {
		s.sendProgress()
	}
}

func (e *Editor) setWaiting(on bool) {
	if e != nil {
		e.screen.setWaiting(on)
	}
}
