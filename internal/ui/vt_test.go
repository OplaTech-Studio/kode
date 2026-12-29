package ui

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestVTSplitSequencesAcrossWrites(t *testing.T) {
	t.Parallel()

	t.Run("escape escape keeps the escape state", func(t *testing.T) {
		t.Parallel()
		v := newVT(20, 5, 100)
		v.write([]byte("\x1b\x1b[31mred"))
		line := v.lines[0].cells
		if got := lineText(line); got != "red" {
			t.Fatalf("text = %q, want the second ESC to leave the escape state alone", got)
		}
		if fg := line[0].st.fg; fg != colorIndexed|1 {
			t.Errorf("fg = %#x, want red", fg)
		}
	})

	t.Run("CSI split between writes", func(t *testing.T) {
		t.Parallel()
		v := newVT(20, 5, 100)
		v.write([]byte("a\x1b[3"))
		v.write([]byte("1mb"))
		line := v.lines[0].cells
		if got := lineText(line); got != "ab" {
			t.Fatalf("text = %q", got)
		}
		if line[0].st.fg != 0 || line[1].st.fg != colorIndexed|1 {
			t.Errorf("styles = %+v, want only b red", line[:2])
		}
	})

	t.Run("OSC split between writes", func(t *testing.T) {
		t.Parallel()
		v := newVT(20, 5, 100)
		v.write([]byte("\x1b]8;;https://x"))
		v.write([]byte(".dev\x1b\\l\x1b]8;;\x1b\\"))
		line := v.lines[0].cells
		if got := lineText(line); got != "l" {
			t.Fatalf("text = %q", got)
		}
		if line[0].link != 1 || v.links[1] != "https://x.dev" {
			t.Errorf("link = %d %q, want https://x.dev", line[0].link, v.links[line[0].link])
		}
	})

	t.Run("OSC ended by ESC starts the next sequence", func(t *testing.T) {
		t.Parallel()
		v := newVT(20, 5, 100)
		v.write([]byte("\x1b]8;;https://a\x1b[31mR"))
		line := v.lines[0].cells
		if got := lineText(line); got != "R" {
			t.Fatalf("text = %q", got)
		}
		if line[0].st.fg != colorIndexed|1 || v.links[line[0].link] != "https://a" {
			t.Errorf("cell = %+v link %q, want red R linked to a", line[0], v.links[line[0].link])
		}
	})

	t.Run("DCS split between writes", func(t *testing.T) {
		t.Parallel()
		v := newVT(20, 5, 100)
		v.write([]byte("a\x1b_"))
		v.write([]byte("payload"))
		v.write([]byte("\x1b\\b"))
		if got := lineText(v.lines[0].cells); got != "ab" {
			t.Errorf("text = %q, want the DCS bytes dropped", got)
		}
	})
}

func TestVTAbortsOSCAndStringSequences(t *testing.T) {
	t.Parallel()

	// CAN and SUB abort an OSC sequence without applying it.
	v := newVT(20, 5, 100)
	v.write([]byte("\x1b]8;;https://a\x07x\x1b]8;;https://b\x18y\x1b]8;;https://c\x1az"))
	if got := lineText(v.lines[0].cells); got != "xyz" {
		t.Fatalf("text = %q", got)
	}
	if len(v.links) != 2 || v.links[1] != "https://a" {
		t.Errorf("links = %q, want only a kept", v.links)
	}
	for _, c := range v.lines[0].cells {
		if c.link != 1 {
			t.Errorf("cell %q link = %d, want the aborted targets ignored", c.ch, c.link)
		}
	}

	// CAN and SUB abort a DCS, APC or PM string too; its bytes never print.
	w := newVT(20, 5, 100)
	w.write([]byte("\x1b_ignored\x18after\x1b^ignored\x1azap"))
	if got := lineText(w.lines[0].cells); got != "afterzap" {
		t.Errorf("text = %q, want afterzap", got)
	}
}

func TestVTBackspaceAndTab(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	v.write([]byte("abc\x08X"))
	if got := lineText(v.lines[0].cells); got != "abX" {
		t.Errorf("backspace over c = %q, want abX", got)
	}
	v.write([]byte("\r\x08\x08Z"))
	if got := lineText(v.lines[0].cells); got != "ZbX" {
		t.Errorf("backspace at column 0 = %q, want ZbX", got)
	}

	// A backspace cancels a pending wrap instead of moving to the next row.
	p := newVT(5, 5, 100)
	p.write([]byte("abcde\x08X"))
	if got := strings.Join(vtText(p), "|"); got != "abcXe" {
		t.Errorf("backspace at wrap = %q, want abcXe on one row", got)
	}

	// A tab stops at the next multiple of eight, clamped to the last column.
	q := newVT(20, 5, 100)
	q.write([]byte("a\tb"))
	if got := lineText(q.lines[0].cells); got != "a       b" {
		t.Errorf("tab = %q, want b at column 8", got)
	}
	r := newVT(10, 5, 100)
	r.write([]byte("\t\t\tx"))
	if got := lineText(r.lines[0].cells); got != strings.Repeat(" ", 9)+"x" || len(vtText(r)) != 1 {
		t.Errorf("tabs past the last stop = %q (%d rows), want x in the last column", got, len(vtText(r)))
	}
}

func TestVTCombiningMarksOnWrappedAndWideCells(t *testing.T) {
	t.Parallel()

	// A mark after a cell written in the last column joins that cell.
	v := newVT(5, 5, 100)
	v.write([]byte("abcde"))
	v.write([]byte("\u0301"))
	line := v.lines[0].cells
	if line[4].ch != "e\u0301" {
		t.Errorf("last cell = %q, want e with the mark", line[4].ch)
	}
	if v.col != 4 || !v.wrapNext || len(vtText(v)) != 1 {
		t.Errorf("cursor = %d wrap %v rows %d", v.col, v.wrapNext, len(vtText(v)))
	}
	v.write([]byte("f"))
	if got := strings.Join(vtText(v), "|"); got != "abcde\u0301|f" {
		t.Errorf("rows after wrap = %q", got)
	}

	// A mark after a wide grapheme skips its continuation cell.
	w := newVT(10, 5, 100)
	w.write([]byte("漢"))
	w.write([]byte("\u0301"))
	cells := w.lines[0].cells
	if cells[0].ch != "漢\u0301" || cells[0].w != 2 || cells[1].w != 0 || w.col != 2 {
		t.Errorf("cells = %+v col %d, want the mark on the wide cell", cells, w.col)
	}
}

func TestVTReplacesBadBytesAndOverlongGraphemes(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	v.write([]byte("a\xffb"))
	cells := v.lines[0].cells
	if got := lineText(cells); got != "a\uFFFDb" {
		t.Errorf("text = %q, want the invalid byte shown as a replacement character", got)
	}
	for _, c := range cells {
		if !utf8.ValidString(c.ch) {
			t.Errorf("cell holds invalid UTF-8: %q", c.ch)
		}
	}

	// A single grapheme cluster of many marks is cut to the cell ceiling on a
	// rune boundary.
	long := "e" + strings.Repeat("\u0301", 40)
	w := newVT(20, 5, 100)
	w.write([]byte(long))
	ch := w.lines[0].cells[0].ch
	if len(ch) > maxCellBytes || len(ch) < maxCellBytes-3 {
		t.Errorf("cell holds %d bytes, want it cut to at most %d", len(ch), maxCellBytes)
	}
	if !utf8.ValidString(ch) || !strings.HasPrefix(long, ch) {
		t.Errorf("cell = %q, want a valid prefix of the cluster", ch)
	}
}

func TestVTOverwritingHalfOfAWideGrapheme(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 100)
	v.write([]byte("漢z"))
	v.write([]byte("\rx"))
	cells := v.lines[0].cells
	if cells[0].ch != "x" || cells[1] != blankCell || cells[2].ch != "z" {
		t.Errorf("cells = %+v, want the right half of the wide cell blanked", cells[:3])
	}
	if got := lineText(cells); got != "x z" {
		t.Errorf("text = %q, want x z", got)
	}
}

func TestVTStylesAndColors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		seq  string
		want cellStyle
	}{
		{"italic", "\x1b[3m", cellStyle{attrs: attrItalic}},
		{"underline", "\x1b[4m", cellStyle{attrs: attrUnderline}},
		{"inverse", "\x1b[7m", cellStyle{attrs: attrInverse}},
		{"strike", "\x1b[9m", cellStyle{attrs: attrStrike}},
		{"bold and dim cleared by 22", "\x1b[1;2;3m\x1b[22m", cellStyle{attrs: attrItalic}},
		{"bold cleared by 21", "\x1b[1m\x1b[21m", cellStyle{}},
		{"italic underline inverse strike cleared", "\x1b[3;4;7;9m\x1b[23;24;27;29m", cellStyle{}},
		{"bright foreground", "\x1b[91m", cellStyle{fg: colorIndexed | 9}},
		{"bright background", "\x1b[101m", cellStyle{bg: colorIndexed | 9}},
		{"foreground and background", "\x1b[31;42m", cellStyle{fg: colorIndexed | 1, bg: colorIndexed | 2}},
		{"default foreground", "\x1b[31;42m\x1b[39m", cellStyle{bg: colorIndexed | 2}},
		{"default background", "\x1b[31;42m\x1b[49m", cellStyle{fg: colorIndexed | 1}},
		{"empty SGR resets", "\x1b[1m\x1b[m", cellStyle{}},
		{"incomplete foreground color", "\x1b[1;38;9m", cellStyle{attrs: attrBold}},
		{"incomplete background color", "\x1b[31;48;5m\x1b[3m", cellStyle{fg: colorIndexed | 1, attrs: attrItalic}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := newVT(10, 2, 10)
			v.write([]byte(tc.seq + "a"))
			got := v.lines[0].cells
			if len(got) != 1 || got[0].ch != "a" {
				t.Fatalf("cells = %+v, want one plain a", got)
			}
			if got[0].st != tc.want {
				t.Errorf("style = %+v, want %+v", got[0].st, tc.want)
			}
		})
	}
}

func TestVTRendersBrightColorsAndOpenLinks(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	v.write([]byte("\x1b[91;101mR\x1b[0m"))
	var b bytes.Buffer
	v.renderRow(&b, 0, 20)
	if got, want := b.String(), "\x1b[0;91;101mR\x1b[0m"; got != want {
		t.Errorf("render = %q, want %q", got, want)
	}

	// A link still open on the last cell is closed at the end of the row.
	w := newVT(20, 5, 100)
	w.write([]byte("\x1b]8;;https://x\x1b\\link"))
	b.Reset()
	w.renderRow(&b, 0, 20)
	if got, want := b.String(), osc8Open("https://x")+"link"+osc8Close; got != want {
		t.Errorf("render = %q, want %q", got, want)
	}
}

func TestVTCSIParamDefaults(t *testing.T) {
	t.Parallel()

	// A zero or missing parameter means one, as in a terminal.
	v := newVT(10, 5, 100)
	v.write([]byte("abcdef\x1b[0DX"))
	if got := lineText(v.lines[0].cells); got != "abcdeX" {
		t.Errorf("after 0D = %q, want one column left of the end", got)
	}
	p := newVT(10, 5, 100)
	p.write([]byte("a\x1b[0CX"))
	if got := lineText(p.lines[0].cells); got != "a X" {
		t.Errorf("after 0C = %q, want one column right", got)
	}

	// A row-only cursor position leaves the column at one.
	w := newVT(10, 5, 100)
	w.write([]byte("\x1b[3Hx"))
	rows := vtText(w)
	if len(rows) != 3 || rows[0] != "" || rows[1] != "" || rows[2] != "x" {
		t.Errorf("rows = %q, want x at row 3 column 1", rows)
	}
}

func TestVTEraseModes(t *testing.T) {
	t.Parallel()

	t.Run("erase to cursor on a line", func(t *testing.T) {
		t.Parallel()
		v := newVT(10, 5, 100)
		v.write([]byte("abcdef\x1b[4G\x1b[1K"))
		if got := lineText(v.lines[0].cells); got != "    ef" {
			t.Errorf("after EL 1 = %q, want the first four columns blank", got)
		}
	})

	t.Run("erase from the right half of a wide cell", func(t *testing.T) {
		t.Parallel()
		v := newVT(10, 5, 100)
		v.write([]byte("漢abc\x1b[2G\x1b[K"))
		cells := v.lines[0].cells
		if len(cells) != 1 || cells[0] != blankCell {
			t.Errorf("cells = %+v, want one blank cell with the wide cell gone", cells)
		}
		var b bytes.Buffer
		v.renderRow(&b, 0, 10)
		if got := b.String(); got != " " {
			t.Errorf("render = %q, want a blank row", got)
		}
	})

	t.Run("erase from the screen top to the cursor", func(t *testing.T) {
		t.Parallel()
		v := newVT(10, 4, 50)
		v.write([]byte("aa\nbb\ncc"))
		v.write([]byte("\x1b[1J"))
		if got := strings.Join(vtText(v), "|"); got != "||" {
			t.Errorf("rows = %q, want every row up to the cursor blank", got)
		}
		if v.row != 2 || v.col != 2 {
			t.Errorf("cursor = %d,%d, want 2,2 where it was", v.row, v.col)
		}
	})

	t.Run("erase the whole screen keeps scrollback", func(t *testing.T) {
		t.Parallel()
		v := newVT(10, 3, 50)
		v.write([]byte("l1\nl2\nl3\nl4\nl5"))
		v.write([]byte("\x1b[2J"))
		if got := strings.Join(vtText(v), "|"); got != "l1|l2" {
			t.Errorf("rows = %q, want the rows above the screen kept", got)
		}
	})

	t.Run("erase the whole screen when nothing is above it", func(t *testing.T) {
		t.Parallel()
		v := newVT(10, 5, 50)
		v.write([]byte("x\ny"))
		v.write([]byte("\x1b[2J"))
		if got := vtText(v); len(got) != 1 || got[0] != "" {
			t.Errorf("rows = %q, want one empty row", got)
		}
	})
}

func TestVTFreezesAndThawsWideCells(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 100)
	v.write([]byte("漢b\n"))
	v.freeze(1)
	if v.lines[0].frozen == "" || v.lines[0].cells != nil {
		t.Fatalf("row not frozen: %+v", v.lines[0])
	}
	if got := strings.Join(vtText(v), "|"); got != "漢b|" {
		t.Errorf("thawed rows = %q, want 漢b", got)
	}
	cells := v.appendCells(nil, 0)
	if len(cells) != 3 || cells[0].ch != "漢" || cells[0].w != 2 || cells[1].w != 0 || cells[2].ch != "b" {
		t.Errorf("thawed cells = %+v", cells)
	}
	var b bytes.Buffer
	v.renderRow(&b, 0, 10)
	if got, want := b.String(), "漢b"; got != want {
		t.Errorf("render = %q, want %q", got, want)
	}

	// Editing the frozen row thaws it first.
	v.write([]byte("\x1b[1A\rX"))
	if v.lines[0].frozen != "" {
		t.Error("row still frozen after it was edited")
	}
	if got := lineText(v.appendCells(nil, 0)); got != "X b" {
		t.Errorf("after editing = %q, want X b", got)
	}
}

func TestVTRenderClipsWideGraphemeAtEdge(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 100)
	v.write([]byte("a漢b"))
	var b bytes.Buffer
	if n := v.renderRow(&b, 0, 2); n != 2 {
		t.Errorf("drew %d columns, want 2", n)
	}
	if got := b.String(); got != "a " {
		t.Errorf("cut render = %q, want the wide grapheme as a space", got)
	}
	b.Reset()
	if n := v.renderRow(&b, 0, 4); n != 4 {
		t.Errorf("drew %d columns, want 4", n)
	}
	if got := b.String(); got != "a漢b" {
		t.Errorf("full render = %q, want a漢b", got)
	}
}

func TestVTLinkTargetsReusedAndCapped(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	v.write([]byte("\x1b]8;;https://a\x1b\\x\x1b]8;;\x1b\\y\x1b]8;;https://a\x1b\\z"))
	if len(v.links) != 2 || v.links[1] != "https://a" {
		t.Errorf("links = %q, want the target stored once", v.links)
	}
	cells := v.lines[0].cells
	if cells[0].link != 1 || cells[1].link != 0 || cells[2].link != 1 {
		t.Errorf("cell links = %d,%d,%d, want the same id both times", cells[0].link, cells[1].link, cells[2].link)
	}
	var b bytes.Buffer
	v.renderRow(&b, 0, 20)
	if n := strings.Count(b.String(), osc8Open("https://a")); n != 2 {
		t.Errorf("open links in render = %d, want 2", n)
	}

	// The table is capped: targets past maxVTLinks show as plain text.
	w := newVT(10, 5, 100)
	var buf bytes.Buffer
	for i := range maxVTLinks - 1 {
		buf.WriteString("\x1b]8;;u" + strconv.Itoa(i) + "\x1b\\x\r")
	}
	w.write(buf.Bytes())
	if len(w.links) != maxVTLinks || w.links[maxVTLinks-1] != "u"+strconv.Itoa(maxVTLinks-2) {
		t.Fatalf("table holds %d links, want the cap %d", len(w.links), maxVTLinks)
	}
	w.write([]byte("\x1b]8;;https://over\x1b\\x\r"))
	if w.link != 0 || w.lines[0].cells[0].link != 0 {
		t.Errorf("link = %d cell link = %d, want the target past the cap dropped", w.link, w.lines[0].cells[0].link)
	}
	b.Reset()
	w.renderRow(&b, 0, 10)
	if got := b.String(); got != "x" {
		t.Errorf("render = %q, want plain x for the refused target", got)
	}
}

func TestVTReflowKeepsPendingWrapAndCursor(t *testing.T) {
	t.Parallel()

	// Reflowing a row of the same width keeps the pending wrap, so the next
	// cell goes to a new row.
	v := newVT(10, 5, 100)
	v.write([]byte("abcdefghij"))
	v.reflow(len(v.lines), -1)
	v.write([]byte("k"))
	if got := strings.Join(vtText(v), "|"); got != "abcdefghij|k" {
		t.Errorf("rows = %q, want k on a new row", got)
	}

	// The cursor stays on the cell it was on when a line is cut again.
	w := newVT(10, 5, 100)
	w.write([]byte("abcdefghijklmno"))
	w.write([]byte("\x1b[1A\r\x1b[3C"))
	w.width = 6
	w.reflow(len(w.lines), -1)
	w.write([]byte("X"))
	if got := strings.Join(vtText(w), "|"); got != "abcXef|ghijkl|mno" {
		t.Errorf("narrowed rows = %q, want X where the cursor was", got)
	}

	// A pending wrap in a row cut again keeps the cursor past the last cell.
	p := newVT(5, 5, 100)
	p.write([]byte("abcde"))
	p.width = 3
	p.reflow(len(p.lines), -1)
	p.write([]byte("X"))
	if got := strings.Join(vtText(p), "|"); got != "abc|deX" {
		t.Errorf("rows after narrowing = %q, want deX", got)
	}
}

func TestVTReflowTrimsTrailingBlanksAndMarks(t *testing.T) {
	t.Parallel()

	// Widening drops the blanks a wrapped row ended with.
	v := newVT(5, 5, 100)
	v.write([]byte("abcdefg   "))
	if got := strings.Join(vtText(v), "|"); got != "abcde|fg" {
		t.Fatalf("at width 5 = %q", got)
	}
	v.width = 10
	v.reflow(len(v.lines), -1)
	if len(v.lines) != 1 || len(v.lines[0].cells) != 7 {
		t.Errorf("rows = %d cells = %d, want one row of 7", len(v.lines), len(v.lines[0].cells))
	}
	if got := vtText(v); got[0] != "abcdefg" {
		t.Errorf("row = %q, want abcdefg", got[0])
	}

	// A mark on a wrapped row of only blanks stays on the line's last row.
	m := newVT(5, 5, 100)
	m.write([]byte("abcde \nXYZ\n"))
	m.width = 10
	if got := m.reflow(len(m.lines), 1); got != 0 {
		t.Errorf("mark row = %d, want 0 (the blank row joined the line above)", got)
	}
	if got := strings.Join(vtText(m), "|"); got != "abcde|XYZ|" {
		t.Errorf("rows = %q", got)
	}

	// A mark in the rows that stay as they are shifts with them.
	n := newVT(10, 5, 100)
	n.write([]byte("abcdefghij\nbbb\nccc\n"))
	n.width = 5
	if got := n.reflow(1, 2); got != 3 {
		t.Errorf("mark row = %d, want 3 after the first line became two rows", got)
	}
	if got := strings.Join(vtText(n), "|"); got != "abcde|fghij|bbb|ccc|" {
		t.Errorf("rows = %q", got)
	}
	n.write([]byte("next"))
	if got := vtText(n); got[len(got)-1] != "next" {
		t.Errorf("cursor did not follow to the last row: %q", got)
	}
}

// A line that no longer fits is cut between words, with its next rows under its text,
// and is the same line again when there is room.
func TestVTReflowCutsBetweenWords(t *testing.T) {
	t.Parallel()
	const answer = "\u23fa Two words fit here and the others go down"
	for _, tc := range []struct{ line, narrow string }{
		{answer, "\u23fa Two words fit|  here and the|  others go down"},
		{"  plain text under an answer", "  plain text|  under an answer"},
		{"  - an item of a list with words", "  - an item of a|    list with|    words"},
		{"aaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaa|aaaaaaa"},
		{"  漢字漢字漢字漢字漢字漢字", "  漢字漢字漢字漢|  字漢字漢字"},
		{"  exactly fifteen words here", "  exactly fifteen|  words here"},
		{"                      deep", "|     deep"},
	} {
		v := newVT(60, 5, 100)
		v.write([]byte(tc.line + "\nnext\n"))
		v.width = 17
		v.reflow(len(v.lines), -1)
		if got := strings.Join(vtText(v), "|"); got != tc.narrow+"|next|" {
			t.Errorf("%q becomes %q, want %q", tc.line, got, tc.narrow)
		}
		for r := range v.lines {
			if n := v.lineLen(r); n > 17 {
				t.Errorf("%q: row %d has %d columns", tc.line, r, n)
			}
		}
		v.width = 11
		v.reflow(len(v.lines), -1)
		v.width = 60
		v.reflow(len(v.lines), -1)
		if got := strings.Join(vtText(v), "|"); got != strings.TrimRight(tc.line, " ")+"|next|" {
			t.Errorf("%q is %q again", tc.line, got)
		}
	}
}

// A picture is hidden at the right edge and not cut in two, and the rows that a shaded
// prompt gets are shaded from their first column.
func TestVTReflowKeepsPicturesAndShades(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]string{"in cells": strings.Repeat(imageCell, 40), "of half blocks": "  " + strings.Repeat("\u2580", 38)} {
		v := newVT(60, 5, 100)
		v.write([]byte(row + "\n" + row + "\nnext\n"))
		v.width = 20
		v.reflow(len(v.lines), -1)
		if n := len(v.lines); n != 4 || v.lineLen(0) != 40 {
			t.Errorf("a picture %s has %d rows, the first %d columns", name, n, v.lineLen(0))
		}
	}
	v := newVT(60, 5, 100)
	v.write([]byte("\x1b[48;5;236m > a prompt that needs more than one row \x1b[0m\n"))
	v.width = 20
	v.reflow(len(v.lines), -1)
	if len(v.lines) < 3 {
		t.Fatalf("%d rows", len(v.lines))
	}
	for r := range v.lines[:len(v.lines)-1] {
		for c, cl := range v.appendCells(nil, r) {
			if cl.st.bg != colorIndexed|236 {
				t.Errorf("row %d has no shade at column %d", r, c)
			}
		}
	}
}

func TestVTReflowDropsRowsPastMaxLines(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 4)
	v.write([]byte("abcdefghij"))
	v.width = 2
	if got := v.reflow(len(v.lines), 0); got != 0 {
		t.Errorf("mark row = %d, want it clamped to 0", got)
	}
	if got := strings.Join(vtText(v), "|"); got != "cd|ef|gh|ij" {
		t.Errorf("rows = %q, want the oldest row dropped", got)
	}
	if v.dropped != 1 || len(v.lines) != 4 {
		t.Errorf("dropped %d, rows %d, want 1 and 4", v.dropped, len(v.lines))
	}
	v.write([]byte("X"))
	if got := strings.Join(vtText(v), "|"); got != "ef|gh|ij|X" {
		t.Errorf("rows after writing = %q, want X wrapped onto a new row", got)
	}
}

func TestVTPruneKeepsLinksStillInUse(t *testing.T) {
	t.Parallel()

	v := newVT(40, 4, 6)
	for range 12 {
		v.write([]byte("\x1b]8;;https://a\x1b\\x\x1b]8;;\x1b\\\n"))
	}
	if v.dropped < 6 {
		t.Fatalf("dropped %d rows, want the link table pruned", v.dropped)
	}
	if len(v.links) != 2 || v.links[1] != "https://a" {
		t.Errorf("links = %q, want the target still in use kept", v.links)
	}
	for r := range v.lines {
		for _, c := range v.appendCells(nil, r) {
			if c.w != 0 && c.link != 1 {
				t.Errorf("row %d cell %q link = %d, want 1", r, c.ch, c.link)
			}
		}
	}
}

func TestVTPruneRemapsLinksOfFrozenRows(t *testing.T) {
	t.Parallel()

	v := newVT(40, 4, 10)
	for i := range 19 {
		v.freeze(v.screenTop())
		uri := "https://x.dev/" + strconv.Itoa(i)
		v.write([]byte("\x1b]8;;" + uri + "\x1b\\line" + strconv.Itoa(i) + "\x1b]8;;\x1b\\\n"))
	}
	if v.dropped < 10 {
		t.Fatalf("dropped %d rows, want the link table pruned", v.dropped)
	}
	if len(v.links) != 10 || v.links[1] != "https://x.dev/10" || v.links[9] != "https://x.dev/18" {
		t.Fatalf("links = %q, want only the targets still on the screen", v.links)
	}
	foundFrozen := false
	for r, text := range vtText(v) {
		if !strings.HasPrefix(text, "line") {
			continue
		}
		if v.lines[r].frozen != "" {
			foundFrozen = true
		}
		var b bytes.Buffer
		v.renderRow(&b, r, 40)
		want := osc8Open("https://x.dev/"+strings.TrimPrefix(text, "line")) + text + osc8Close
		if got := b.String(); got != want {
			t.Errorf("row %d render = %q, want %q", r, got, want)
		}
	}
	if !foundFrozen {
		t.Error("no frozen row left after pruning, the test did not reach the remap")
	}
}
