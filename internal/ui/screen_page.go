package ui

// page is what fills the screen above the input box: kode's conversation, or
// that of a sub-agent the user looks at.
type page struct {
	vt   *vt
	live int // rows at the bottom of the vt that belong to the live region
	// follow keeps the view at the bottom; otherwise topAbs (counting
	// dropped lines) is the first line shown.
	follow    bool
	topAbs    int
	newBlocks int
	lastTool  bool
}

// resize lays the page out for the terminal's size. A new width cuts its lines
// anew; a new height alone only draws the blocks again, as one may fit it.
func (p *page) resize(cols, rows int) {
	t := p.vt
	if t.width == cols && (t.height == rows || len(t.blocks) == 0) {
		t.height = rows
		return
	}
	t.width, t.height = cols, rows
	p.lay()
}

// lay cuts the lines of the page for its width and draws its blocks.
func (p *page) lay() {
	t := p.vt
	t.dropBlocks()
	mark := p.topAbs - t.dropped
	top := t.reflow(len(t.lines)-min(p.live, len(t.lines)), mark)
	if !p.follow {
		p.topAbs = top + t.dropped
	}
	t.col = min(t.col, t.width-1)
}

// showPage puts text, which may have grown since the last call, in the place
// of the conversation, which goes on behind it. A question or dialog, which
// takes the input box away, shows the conversation again until it is answered.
func (s *Screen) showPage(text string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.syncSizeLocked()
	if !s.paged {
		s.stopIntroLocked()
		s.paged, s.other, s.pageText = true, page{follow: true}, ""
	}
	p := &s.other
	if s.flipped {
		p = &s.page
	}
	if p.vt == nil || text != s.pageText {
		s.pageText = text
		p.vt = newVT(s.cols, s.rows, maxScreenLines)
		p.vt.passthrough = s.passOnLocked
		p.vt.write([]byte(text))
		s.scheduleLocked()
	}
	s.placePageLocked()
}

// closePage shows the conversation again.
func (s *Screen) closePage() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closePageLocked()
}

func (s *Screen) closePageLocked() {
	if !s.paged {
		return
	}
	s.paged, s.pagePinned = false, false
	s.placePageLocked()
	s.other, s.pageText = page{}, ""
}

// placePageLocked puts in front what is to be drawn now.
func (s *Screen) placePageLocked() {
	if want := s.paged && (s.dockRows > 0 || s.pagePinned); want != s.flipped {
		s.flipLocked()
		s.sel = selection{}
		s.scheduleLocked()
	}
}

func (s *Screen) flipLocked() {
	s.page, s.other = s.other, s.page
	s.flipped = !s.flipped
}

// onConversationLocked makes the conversation the page that is written to
// until the func it returns runs.
func (s *Screen) onConversationLocked() func() {
	if !s.flipped {
		return func() { /* the conversation is already the page */ }
	}
	s.flipLocked()
	return s.flipLocked
}
