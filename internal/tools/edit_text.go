package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// textEdit is one replacement of edit_file.
type textEdit struct {
	OldText, NewText string
	ReplaceAll       bool
}

// sentEdit is a textEdit as the model sends it.
type sentEdit struct {
	OldText    string  `json:"old_text"`
	NewText    *string `json:"new_text"` // nil when the call has none, which must not delete the old text
	ReplaceAll bool    `json:"replace_all"`
}

type editFileArgs struct {
	Path string `json:"path"`
	sentEdit
	Sent  []sentEdit `json:"edits"`
	Edits []textEdit `json:"-"` // every replacement, also one given as old_text and new_text
}

// decodeEditFileArgs reads an edit_file call.
func decodeEditFileArgs(raw json.RawMessage) (editFileArgs, *CallOutput) {
	args, argErr := DecodeToolArgs[editFileArgs](raw, "edit_file")
	if argErr != nil {
		return args, argErr
	}
	switch {
	case len(args.Sent) == 0:
		args.Sent = []sentEdit{args.sentEdit}
	case args.OldText != "" || args.NewText != nil && *args.NewText != "":
		return args, &CallOutput{Content: "edit_file: give old_text and new_text, or edits, not both", IsError: true}
	}
	for _, e := range args.Sent {
		edit := textEdit{OldText: e.OldText, ReplaceAll: e.ReplaceAll}
		if e.NewText != nil {
			edit.NewText = *e.NewText
		}
		args.Edits = append(args.Edits, edit)
	}
	changes := slices.ContainsFunc(args.Edits, func(e textEdit) bool { return e.OldText != e.NewText })
	for i, e := range args.Edits {
		problem := ""
		switch {
		case e.OldText == "":
			problem = "old_text must not be empty"
		case args.Sent[i].NewText == nil:
			problem = `new_text is missing; send "" to take old_text out`
		case !changes:
			problem = "old_text and new_text are identical"
		default:
			continue
		}
		return args, &CallOutput{Content: "edit_file: " + editLabel(args.Edits, i) + problem, IsError: true}
	}
	return args, nil
}

// editLabel names one edit of several in a message.
func editLabel(edits []textEdit, i int) string {
	if len(edits) < 2 {
		return ""
	}
	return fmt.Sprintf("edit %d of %d: ", i+1, len(edits))
}

var errNotFound = errors.New("old_text not found in file")

// applyEdits makes the edits in order, each on the result of the one before,
// or none of them. The preview shown for approval and the write both go
// through it, so they cannot differ. note tells the model what it did besides
// a plain replacement.
func applyEdits(relPath, content string, edits []textEdit) (edited, note string, failed *CallOutput) {
	var notes []string
	before := content
	for i, e := range edits {
		if failed = wouldMixEncodings(relPath, before, e.OldText, e.NewText); failed != nil {
			return "", "", failed
		}
		if e.OldText == e.NewText { // no reason to have the others written again
			notes = append(notes, editLabel(edits, i)+"changed nothing: old_text and new_text are identical")
			continue
		}
		next, did, err := replaceText(content, e)
		if err != nil {
			msg := fmt.Sprintf("edit_file %s: %s%v", relPath, editLabel(edits, i), err)
			if len(edits) > 1 {
				msg += "; no edit was made"
			}
			switch {
			case !errors.Is(err, errNotFound):
			case strings.Contains(strings.ReplaceAll(before, "\r\n", "\n"), e.OldText):
				msg += ". It was there until an earlier edit of this call changed it: join the two edits, or write old_text as it is after that one"
			default:
				msg += lookedLike(before, e.OldText)
			}
			return "", "", &CallOutput{Content: msg, IsError: true}
		}
		content = next
		if did != "" {
			notes = append(notes, editLabel(edits, i)+did)
		}
	}
	return content, strings.Join(notes, "\n"), nil
}

// replaceText makes one edit: the only occurrence of the old text, or each.
//
// A file with CRLF line ends is matched the way read_file shows it, with LF,
// and the new text takes the line end used at the edited place; bytes outside
// a match never change. An old text that spells out a carriage return is
// matched, and the new text written, byte for byte.
func replaceText(content string, e textEdit) (edited, note string, err error) {
	view := content
	if !strings.Contains(e.OldText, "\r") {
		view = strings.ReplaceAll(content, "\r\n", "\n")
	}
	count := strings.Count(view, e.OldText)
	if count == 0 {
		var ok bool
		if e, ok = withoutCopiedTab(e); ok {
			count = strings.Count(view, e.OldText)
			note = "matched without the tab that read_file puts between line number and text, which old_text and new_text had at the start of each line after the first"
		}
	}
	if count == 0 {
		return "", "", errNotFound
	}
	first := strings.Index(view, e.OldText)
	switch {
	// Searched again from the next byte: strings.Count skips matches that overlap.
	case !e.ReplaceAll && strings.Contains(view[first+1:], e.OldText):
		return "", "", fmt.Errorf("old_text matched %d locations; include more surrounding lines to make old_text unique, or set replace_all", max(2, count))
	case len(content)+count*(len(e.NewText)+strings.Count(e.NewText, "\n")-len(e.OldText)) > maxReadableFileBytes:
		return "", "", fmt.Errorf("the file would grow over the %d MiB that kode reads", maxReadableFileBytes>>20)
	}
	if e.ReplaceAll {
		note = strings.TrimPrefix(note+"; "+fmt.Sprintf("replaced %d %s", count, textutil.Plural(count, "occurrence", "occurrences")), "; ")
	}
	return replaceMatches(content, view, e), note, nil
}

// replaceMatches replaces every match of e in view, which is content or
// content with its CRLF read as LF.
func replaceMatches(content, view string, e textEdit) string {
	var out strings.Builder
	at, off, copied := 0, 0, 0 // the same place in view and in content; content written so far
	advance := func(n int) int {
		if len(view) == len(content) {
			return n
		}
		for ; at < n; at++ {
			if strings.HasPrefix(content[off:], "\r\n") {
				off++
			}
			off++
		}
		return off
	}
	for next := 0; ; {
		i := strings.Index(view[next:], e.OldText)
		if i < 0 {
			break
		}
		start := advance(next + i)
		next += i + len(e.OldText)
		newText := e.NewText
		if len(view) != len(content) && usesCRLFAt(content, start) {
			newText = strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
		}
		out.WriteString(content[copied:start])
		out.WriteString(newText)
		copied = advance(next)
	}
	out.WriteString(content[copied:])
	return out.String()
}

// withoutCopiedTab undoes the most common slip in copying from read_file: the
// tab after each line number is taken for part of the line. The first line is
// copied from behind it, so only the lines after it carry one tab too many, in
// the new text as in the old. ok is false when one of them does not, or when
// the new text is indented less than the old, which may be right as it is.
func withoutCopiedTab(e textEdit) (_ textEdit, ok bool) {
	oldText, oldTabs := dropLineTabs(e.OldText)
	newText, newTabs := dropLineTabs(e.NewText)
	if oldText == e.OldText || oldTabs == 0 || newTabs < oldTabs {
		return e, false
	}
	e.OldText, e.NewText = oldText, newText
	return e, true
}

// dropLineTabs takes one tab off the start of every line but the first. tabs is
// the fewest a line that is not empty started with.
func dropLineTabs(s string) (dropped string, tabs int) {
	lines := strings.Split(s, "\n")
	tabs = math.MaxInt
	for i, line := range lines[1:] {
		if line != "" {
			tabs = min(tabs, len(line)-len(strings.TrimLeft(line, "\t")))
		}
		lines[i+1] = strings.TrimPrefix(line, "\t")
	}
	return strings.Join(lines, "\n"), tabs
}

// usesCRLFAt reports whether the line holding offset off ends in CRLF. The last
// line, which has no end, takes the one of the line before it.
func usesCRLFAt(content string, off int) bool {
	nl := strings.IndexByte(content[off:], '\n')
	if nl >= 0 {
		nl += off
	} else {
		nl = strings.LastIndexByte(content, '\n')
	}
	return nl > 0 && content[nl-1] == '\r'
}
