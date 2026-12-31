package tools

import (
	"context"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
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

// awaitRow is AwaitLine for a program in a terminal: a row that was not there at first.
func (e *backgroundEntry) awaitRow(ctx context.Context, line *regexp.Regexp) string {
	matching := func() []string {
		return slices.DeleteFunc(strings.Split(e.term.text(), "\n"), func(row string) bool { return !line.MatchString(row) })
	}
	before := matching()
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for running := true; running; {
		select {
		case <-ctx.Done():
			return ""
		case <-e.proc.Done():
			running = false
		case <-look.C:
		}
		for _, row := range matching() {
			if !slices.Contains(before, row) {
				return textutil.EscapeTag(ui.TermSafe(row), processTag)
			}
		}
	}
	return ""
}
