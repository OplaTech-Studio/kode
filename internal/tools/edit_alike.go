package tools

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// An old_text that is not in the file can still name one place for certain. What is written
// there then has to be certain too; where it is not, the edit is refused and says why.

// asInFile returns e with its old text as it stands in view, and what was done for that.
func asInFile(view string, e textEdit) (_ textEdit, note string) {
	for _, try := range []struct {
		fix  func(view string, e textEdit) (textEdit, bool)
		note string
	}{
		{withoutCopiedTab, "matched without the tab that read_file puts between line number and text, which old_text and new_text had at the start of each line after the first"},
		{withoutLineNumbers, "matched without the line numbers of read_file, which old_text had"},
		{inItsCharacters, "matched text that looks the same but is written with other characters (quotes, dashes, blanks, or accents apart from their letter); what stays of it is as it was"},
	} {
		if fixed, ok := try.fix(view, e); ok && strings.Contains(view, fixed.OldText) {
			return fixed, try.note
		}
	}
	return e, ""
}

// numberedLine is a line as read_file shows it.
var numberedLine = textutil.Lazily(`^ *(\d+)\t`)

// withoutLineNumbers takes the numbers of read_file off the lines of the old text, when it is
// where they say, and off those of the new one, of which all have one or none has.
func withoutLineNumbers(view string, e textEdit) (_ textEdit, ok bool) {
	oldText, first := dropLineNumbers(e.OldText)
	if first < 1 || first != lineOf(view, oldText) {
		return e, false
	}
	newText, numbered := dropLineNumbers(e.NewText)
	if numbered < 0 {
		return e, false
	}
	e.OldText, e.NewText = oldText, newText
	return e, true
}

// dropLineNumbers also returns the number of the first line, which may have been copied from
// behind it: 0 when no line has one, and -1 when some others have none.
func dropLineNumbers(s string) (dropped string, first int) {
	lines := strings.Split(s, "\n")
	without := 0
	for i, line := range lines {
		m := numberedLine.Get().FindStringSubmatch(line)
		switch {
		case m == nil && (i == 0 || i == len(lines)-1 && line == ""):
		case m == nil:
			without++
		default:
			if n, err := strconv.Atoi(m[1]); err == nil && first == 0 {
				first = n - i
			}
			lines[i] = line[len(m[0]):]
		}
	}
	if first != 0 && without > 0 {
		return s, -1
	}
	return strings.Join(lines, "\n"), first
}

// lineOf is the line of view, counted from 1, in which the first text like piece begins, or 0.
func lineOf(view, piece string) int {
	at := strings.Index(view, piece)
	if at < 0 || piece == "" {
		return 0
	}
	return strings.Count(view[:at], "\n") + 1
}

// alike writes characters that look the same in one way. Each is one for one.
var alike = strings.NewReplacer(
	"\u2018", "'", "\u2019", "'", "\u201a", "'", "\u201b", "'", "\u201c", `"`, "\u201d", `"`, "\u201e", `"`, "\u201f", `"`,
	"\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2015", "-", "\u2212", "-",
	"\u00a0", " ", "\u2002", " ", "\u2003", " ", "\u2004", " ", "\u2005", " ", "\u2006", " ", "\u2007", " ", "\u2008", " ", "\u2009", " ", "\u200a", " ", "\u202f", " ", "\u205f", " ", "\u3000", " ",
)

// looksAs is s with its accents in the letters and with plain quotes, dashes and blanks.
func looksAs(s string) string { return alike.Replace(norm.NFC.String(s)) }

// letters are the pieces of s that each make one character, with the accents that belong to it.
func letters(s string) (out []string) {
	for s != "" {
		n := norm.NFC.NextBoundaryInString(s, true)
		if n <= 0 {
			n = len(s)
		}
		out, s = append(out, s[:n]), s[n:]
	}
	return out
}

// onlyAlike returns what of view looks as old does, when that is in one place.
func onlyAlike(view, old string) (found string, ok bool) {
	if len(view) > maxHashedBytes {
		return "", false // ponytail: it is gone through letter by letter; a longer file is refused as before
	}
	shown, wanted := looksAs(view), looksAs(old)
	from := strings.Index(shown, wanted)
	if wanted == "" || from < 0 || strings.Contains(shown[from+1:], wanted) {
		return "", false
	}
	at, start, begun := 0, 0, false // in shown, and in view
	rest := view
	for _, letter := range letters(view) {
		if at == from {
			start, begun = len(view)-len(rest), true
		}
		if begun && at == from+len(wanted) {
			return view[start : len(view)-len(rest)], true
		}
		at, rest = at+len(looksAs(letter)), rest[len(letter):]
	}
	return view[start:], begun && at == from+len(wanted)
}

// inItsCharacters finds the old text where the file writes it with characters that look the
// same: curly quotes, other dashes and blanks, and accents that are letters of their own. The
// file keeps its own characters in all that the edit leaves. What the edit takes out has to be
// the same text, as the new one could lack such a character only by mistake.
func inItsCharacters(view string, e textEdit) (_ textEdit, ok bool) {
	found, ok := onlyAlike(view, e.OldText)
	if !ok || e.ReplaceAll {
		return e, false
	}
	theirs, was, is := letters(found), letters(e.OldText), letters(e.NewText)
	if len(theirs) != len(was) {
		return e, false
	}
	same := func(a, b string) bool { return norm.NFC.String(a) == norm.NFC.String(b) }
	head, tail := 0, 0
	for head < min(len(was), len(is)) && same(was[head], is[head]) {
		head++
	}
	for tail < min(len(was), len(is))-head && same(was[len(was)-1-tail], is[len(is)-1-tail]) {
		tail++
	}
	if !slices.EqualFunc(theirs[head:len(theirs)-tail], was[head:len(was)-tail], same) {
		return e, false
	}
	middle := strings.Join(is[head:len(is)-tail], "")
	if norm.NFC.IsNormalString(found) {
		middle = norm.NFC.String(middle)
	} else if norm.NFD.IsNormalString(found) {
		middle = norm.NFD.String(middle)
	}
	e.OldText = found
	e.NewText = strings.Join(theirs[:head], "") + middle + strings.Join(theirs[len(theirs)-tail:], "")
	return e, true
}

// whyNotFound says what is wrong with an old text that is not in content, as far as that can
// be told, and shows the lines that look most like it.
func whyNotFound(content string, e textEdit) string {
	if content == "" {
		return ": it is empty, and write_file fills it"
	}
	view := strings.ReplaceAll(content, "\r\n", "\n")
	if found, ok := onlyAlike(view, e.OldText); ok {
		return ". It is there but for its quotes, dashes, blanks or accents, which are other characters in the file: write them as they are there, or leave them out of old_text" + lookedLike(content, found)
	}
	unescaped := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(e.OldText)
	if unescaped != e.OldText && strings.Contains(view, unescaped) {
		return `. It is there with a line end, a tab or a quote where old_text has \n, \t or \" in two characters, so the texts of this call were escaped twice`
	}
	if text, first := dropLineNumbers(e.OldText); first > 0 && strings.Contains(view, text) {
		return ". It is there without the line numbers, which only read_file shows; leave them out of old_text and new_text"
	}
	why := ""
	if at := lineOf(view, e.NewText); at > 0 && len(e.NewText) >= tellingText {
		why = fmt.Sprintf(". But new_text is there, from line %d on: this edit may have been made before", at)
	}
	return why + lookedLike(content, e.OldText)
}

// tellingText is how long a text is that is not in a file by chance.
const tellingText = 16
