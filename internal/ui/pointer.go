package ui

// The pointers that say what the mouse can do at a place.
const (
	pointerHand = "pointer"
	pointerGrab = "grab"
	pointerHeld = "grabbing"
)

// SetPointers says whether the terminal shows other pointers. Only then it is asked to
// report the mouse also while no button is held.
func (s *Screen) SetPointers(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pointers = on
}

func (s *Screen) hoverOnLocked() string {
	if !s.pointers {
		return ""
	}
	return "\x1b[?1003h"
}

// hoverOffLocked ends the reports and gives the terminal its own pointer back.
func (s *Screen) hoverOffLocked() string {
	if !s.pointers {
		return ""
	}
	s.pointer = ""
	return "\x1b[?1003l" + pointerANSI("")
}

func pointerANSI(shape string) string {
	if shape == "" {
		shape = "default"
	}
	return "\x1b]22;" + shape + "\x1b\\"
}

// hover shows what the mouse at x, y can do.
func (s *Screen) hover(x, y int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on || !s.pointers {
		return
	}
	if shape := s.pointerAtLocked(x, y); shape != s.pointer {
		s.pointer = shape
		_, _ = s.out.Write([]byte(pointerANSI(shape)))
	}
}

func (s *Screen) pointerAtLocked(x, y int) string {
	if s.pill.shown && y-1 == s.pill.row && x-1 >= s.pill.c0 && x-1 < s.pill.c1 {
		return pointerHand
	}
	s.plotMu.Lock()
	defer s.plotMu.Unlock()
	if s.turning != nil {
		return pointerHeld
	}
	if _, _, dock := s.dockPointLocked(x, y); dock || s.overlayOn {
		return ""
	}
	p, ok := s.pointAtLocked(x, y)
	if !ok {
		return ""
	}
	c := s.cellLocked(p)
	switch {
	case isFold(s.vt.links[c.link]):
		return pointerHand
	case s.plotOf(c) != nil:
		return pointerGrab
	}
	return ""
}
