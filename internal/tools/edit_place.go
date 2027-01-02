package tools

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// maxPlaceLines is how many lines of the file a refused edit shows; for more
	// the model has to read it.
	maxPlaceLines = 80
	// placeMargin is how many lines are shown before and after the place.
	placeMargin = 3
)

// lineSpan is the lines from first to last, counted from 1.
type lineSpan struct{ first, last int }

// refuseUnread answers an edit of a file that the agent has not read as it is
// now, without making it. It shows the lines that the edit is about, so the agent
// need not read all of the file to send the edit again.
func (s *sharedFSState) refuseUnread(ctx context.Context, ac AgentContext, target changeTarget, disk []byte, edits []textEdit) CallOutput {
	out := CallOutput{Content: staleReadMessage("edit_file", target.relPath, ac.ReadTracker, target.trackerKey), IsError: true}
	if !s.mayShow(ac, target.relPath, disk) {
		return out
	}
	if holdsNUL(string(disk)) {
		return refuseBinary("edit_file", target.relPath, disk)
	}
	lines := textutil.SplitNormalizedLines(string(disk))
	var spans []lineSpan
	for _, e := range edits {
		span, ok := placeOf(lines, e.OldText)
		if !ok {
			return out
		}
		spans = append(spans, span)
	}
	places := showSpans(lines, spans)
	if places == "" {
		return out
	}
	ac.ReadTracker.record(target.trackerKey, disk, false)
	out.Content += "\nNothing was changed. The lines that the edit is about, as they are now; if it fits them, send it again:\n" + places +
		s.besideFile(ctx, filepath.Dir(target.relPath), target.relPath)
	return out
}

// refuseBinary is for a file that read_file refuses too: to ask for it first leads nowhere.
func refuseBinary(op, relPath string, disk []byte) CallOutput {
	return CallOutput{Content: fmt.Sprintf("%s %s: not done, %s. Only a command changes such a file", op, relPath, unreadable(disk, int64(len(disk)))), IsError: true}
}

// refuseUnseen answers a write over a file that the agent has not read as it is now. It
// shows a small file, so that the agent need not read it to write it again.
func (s *sharedFSState) refuseUnseen(ctx context.Context, ac AgentContext, target changeTarget, disk []byte) CallOutput {
	out := CallOutput{Content: staleReadMessage("write_file", target.relPath, ac.ReadTracker, target.trackerKey), IsError: true}
	if !s.mayShow(ac, target.relPath, disk) {
		return out
	}
	if holdsNUL(string(disk)) {
		return refuseBinary("write_file", target.relPath, disk)
	}
	if len(disk) == 0 || len(disk) > smallOutputBytes {
		return out
	}
	lines := textutil.SplitNormalizedLines(string(disk))
	ac.ReadTracker.Record(target.trackerKey, disk)
	out.Content += "\nNothing was written. The file as it is now; to replace it all the same, send the call again, or change with edit_file what differs:\n" +
		numberLines(lines, 1, len(lines)) + "\n" + s.besideFile(ctx, filepath.Dir(target.relPath), target.relPath)
	return out
}

// mayShow reports whether the agent may see disk, which was read to change relPath, without a
// question. It is judged by what lies there and is looked at again, as another file may have
// been there when disk was read.
func (s *sharedFSState) mayShow(ac AgentContext, relPath string, disk []byte) bool {
	target, unasked := s.unasked(ac, relPath)
	if !unasked {
		return false
	}
	now, failed := readRegularFileViaRoot(target, relPath)
	return failed == nil && bytes.Equal(now, disk)
}

// unasked is where the workspace file relPath lies now, and whether the agent may read it
// there without a question.
func (s *sharedFSState) unasked(ac AgentContext, relPath string) (target resolvedReadTarget, ok bool) {
	target = s.workspaceTarget(relPath, relPath)
	return target, target.denied == nil && !ac.Authorizer.HomeSecret(target.resolved.Abs) && s.workspaceReadDeny(ac, target) == nil
}

// lookedLike shows the lines of content that look most like old, which is not
// in it, or returns "".
func lookedLike(content, old string) string {
	lines := textutil.SplitNormalizedLines(content)
	span, ok := placeOf(lines, old)
	if !ok {
		return ""
	}
	places := showSpans(lines, []lineSpan{span})
	if places == "" {
		return ""
	}
	return ". The lines that look most like it:\n" + places
}

// placeOf finds the lines that hold old, which none do twice, or else those that share most of its
// lines but for the space around them. A line counts for less the more often the
// file has it, so that a "return nil" alone finds no place.
func placeOf(lines []string, old string) (lineSpan, bool) {
	wanted := textutil.SplitNormalizedLines(old)
	around := func(first int) (lineSpan, bool) {
		return lineSpan{max(1, first+1-placeMargin), min(len(lines), first+len(wanted)+placeMargin)}, true
	}
	text, piece := strings.Join(lines, "\n"), strings.ReplaceAll(old, "\r\n", "\n")
	switch i := strings.Index(text, piece); {
	case i >= 0 && strings.Contains(text[i+1:], piece):
		return lineSpan{}, false
	case i >= 0:
		return around(strings.Count(text[:i], "\n"))
	}
	at := make(map[string][]int)
	for i, line := range lines {
		line = strings.TrimSpace(line)
		at[line] = append(at[line], i)
	}
	score := make(map[int]float64) // by the line of the file where old would begin
	counted := 0
	for i, line := range wanted {
		line = strings.TrimSpace(line)
		if !strings.ContainsFunc(line, unicode.IsLetter) {
			continue
		}
		counted++
		found := at[line]
		if len(found) == 0 && (i == 0 || i == len(wanted)-1) { // may be a piece of a line
			found = linesWith(lines, line)
		}
		for _, n := range found {
			score[n-i] += 1 / float64(len(found))
		}
	}
	best, most := 0, 0.0
	for start, sum := range score {
		if sum > most || sum == most && start < best {
			best, most = start, sum
		}
	}
	if most < max(0.5, float64(counted)/3) {
		return lineSpan{}, false
	}
	return around(best)
}

func linesWith(lines []string, piece string) (at []int) {
	for i, line := range lines {
		if strings.Contains(line, piece) {
			at = append(at, i)
		}
	}
	return at
}

// showSpans numbers the lines of spans as read_file does, or returns "" when
// they are too many.
func showSpans(lines []string, spans []lineSpan) string {
	slices.SortFunc(spans, func(a, b lineSpan) int { return cmp.Compare(a.first, b.first) })
	var b strings.Builder
	shown, last := 0, 0
	for _, span := range spans {
		first := max(span.first, last+1)
		if first > span.last {
			continue
		}
		if shown += span.last - first + 1; shown > maxPlaceLines {
			return ""
		}
		if last > 0 && first > last+1 {
			b.WriteString("...\n")
		}
		b.WriteString(numberLines(lines, first, span.last) + "\n")
		last = span.last
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// numberLines shows the lines from first to last, counted from 1.
func numberLines(lines []string, first, last int) string {
	out := make([]string, 0, last-first+1)
	for n := first; n <= last; n++ {
		line, _ := cutLine(lines[n-1], maxReadLineBytes)
		out = append(out, fmt.Sprintf("%d\t%s", n, line))
	}
	return strings.Join(out, "\n")
}
