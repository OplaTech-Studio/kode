package tools

import (
	"context"
	"math"
	"regexp"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// maxWatchedBytes bounds the lines that AwaitLine returns.
const maxWatchedBytes = 2 << 10

// AwaitLine waits until a background process prints a line that matches, beginning with what
// the agent has not read yet, and returns it as the agent may read it. It returns "" once the
// process has ended without one, or ctx has.
func (r *Registry) AwaitLine(ctx context.Context, id string, line *regexp.Regexp) string {
	e, ok := r.fsState.bg.lookup(id)
	if !ok {
		return ""
	}
	if e.term != nil {
		return e.awaitRow(ctx, line)
	}
	read, _, err := r.fsState.bg.await(ctx, id, line, math.MaxInt64, nil)
	if err != nil {
		return ""
	}
	return textutil.TailUTF8(read.text, maxWatchedBytes)
}

// awaitRow is AwaitLine for a program in a terminal: a line that the agent has not seen, which may
// have come while it was thinking.
func (e *backgroundEntry) awaitRow(ctx context.Context, line *regexp.Regexp) string {
	s := e.term
	s.mu.Lock()
	before := s.told
	s.mu.Unlock()
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for running := true; ; {
		if row, ok := s.comes(before, line.MatchString); ok {
			s.mu.Lock()
			s.told = sightOf(s.screen.View(0))
			s.mu.Unlock()
			return textutil.EscapeTag(row, processTag)
		}
		if !running {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-e.proc.Done():
			running = false
		case <-look.C:
		}
	}
}
