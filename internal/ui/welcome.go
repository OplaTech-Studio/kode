package ui

import (
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"
)

const (
	// welcomeArtCol is the column the mascot starts at in the welcome box: after
	// "│ ".
	welcomeArtCol  = 2
	welcomeTextMax = 60 // widest the text column grows, so the box stays compact
	welcomeTextMin = 24 // narrower than this and the sprite is dropped
	welcomeGap     = 3
	welcomeSides   = 5 // "│ " and " │", and the last column, kept free
)

// welcomeLine is a row of the session info in the welcome box, "" for a blank one.
type welcomeLine struct {
	text string
	bold bool
}

// welcomeBox prints the startup banner as a rounded box: the mascot on the left,
// the session info on the right. A Screen draws it again for another size.
func (r *Renderer) welcomeBox(b BannerInfo, tagline string, textMascot bool) {
	if b.Width <= 0 {
		b.Width = defaultTermWidth
	}
	s := r.screen()
	if s == nil {
		text, art := r.welcomeRows(b, tagline, textMascot)
		_, _ = io.WriteString(r.out, text)
		markBannerArt(r.rows.w, art)
		return
	}
	lay := func(cols, rows int) (string, bannerArt) {
		at := b
		at.Width, at.Height = cols, rows
		text, art := r.welcomeRows(at, tagline, textMascot)
		lines := strings.SplitAfter(text, "\n")
		for k := range art.rows {
			line := &lines[len(lines)-art.below-art.rows+k]
			*line = strings.TrimSuffix(*line, "\n") + markOpen + "a;" + strconv.Itoa(k+1) + markEnd + "\n"
		}
		return strings.Join(lines, ""), art
	}
	text, art := lay(b.Width, b.Height)
	_, _ = io.WriteString(r.out, s.tagBlock(text, func(cols, rows int) string {
		again, _ := lay(cols, rows)
		return again
	}))
	markBannerArt(r.rows.w, art)
}

// welcomeRows draws the welcome box for the size in b. Long values end in "…", and a
// terminal too narrow for both columns keeps only the text. One too short for all
// of it gives up the mascot, then the blank rows and the tagline, so that the frame
// is closed and says what runs.
func (r *Renderer) welcomeRows(b BannerInfo, tagline string, textMascot bool) (string, bannerArt) {
	inner := b.Width - welcomeSides
	art, artW, gap := b.Art, b.ArtWidth, welcomeGap
	high := 1 << 10
	if b.Height > 0 {
		high = max(1, b.Height-inputBoxRows-1) // and the blank row above the input box
	}
	textW := inner - artW - gap
	if textW < welcomeTextMin || len(art)+4 > high {
		art, artW, gap, textW = nil, 0, 0, inner
		if r.pet != nil && b.Height >= petMinRows && b.Width >= petMinCols {
			high -= len(r.pet.Rows()) // it stands above the input box while there is no mascot
		}
	}
	texts := welcomeTexts(b, tagline, textW, high-2)
	pad := 1 // the blank rows above and below
	if max(len(art), len(texts))+4 > high {
		pad = 0
	}

	natural := 0
	for _, t := range texts {
		natural = max(natural, uniseg.StringWidth(t.text))
	}
	textW = max(1, min(textW, welcomeTextMax, natural))
	if sw := AxolotlWidth(); textMascot && art != nil && sw > 0 && inner-sw-gap >= welcomeTextMin {
		// As wide as the box around the color sprite, so it keeps its width
		// with colors off; the text column takes the difference.
		textW = max(textW, min(inner-sw-gap, welcomeTextMax, natural)+sw-artW)
	}

	contentW := artW + gap + textW
	border := r.styles.Accent
	var out strings.Builder
	out.WriteString(border("╭"+strings.Repeat("─", contentW+2)+"╮") + "\n")
	rows := max(len(art), len(texts)) + 2*pad
	for i := range rows {
		cell, text := strings.Repeat(" ", artW), strings.Repeat(" ", textW)
		if j := i - pad; j >= 0 && j < len(art) {
			cell = art[j]
		}
		if j := i - pad; j >= 0 && j < len(texts) {
			style := r.styles.Dim
			if texts[j].bold {
				style = r.styles.Bold
			}
			fitted := ellipsize(texts[j].text, textW)
			text = style(fitted) + strings.Repeat(" ", max(0, textW-uniseg.StringWidth(fitted)))
		}
		out.WriteString(border("│") + " " + cell + strings.Repeat(" ", gap) + text + " " + border("│") + "\n")
	}
	out.WriteString(border("╰"+strings.Repeat("─", contentW+2)+"╯") + "\n")
	if len(art) == 0 {
		return out.String(), bannerArt{}
	}
	// The cursor is under the bottom border; the last mascot row is
	// rows+1-len(art) rows above it.
	a := bannerArt{rows: len(art), below: rows + 1 - len(art), col: welcomeArtCol}
	if b.Intro && !textMascot {
		a.intro = axolotlIntro()
	}
	return out.String(), a
}

// welcomeTexts are the rows of the session info, width columns wide at most, in at most
// high rows as far as they can be left out: the blank ones and the tagline first,
// then the key that the row under the input box names, too.
func welcomeTexts(b BannerInfo, tagline string, width, high int) []welcomeLine {
	width = min(width, welcomeTextMax)
	name := welcomeLine{text: TermSafe("kode " + b.Version), bold: true}
	cwd := "cwd: " + ShortenPath(TermSafe(b.CWD), TermSafe(b.HomeDir), max(4, width-len("cwd: ")))
	// A pointer to help, not a second fake prompt above the real one.
	help := func(rows int) (out []welcomeLine) {
		for _, row := range hintRows(width, rows, "", "/help for commands", ShortcutsHint) {
			out = append(out, welcomeLine{text: row})
		}
		return out
	}
	var tag []welcomeLine
	if tagline != "" {
		tag = []welcomeLine{{text: tagline}}
	}
	where, blank := []welcomeLine{{text: cwd}}, []welcomeLine{{}}
	most := slices.Concat([]welcomeLine{name}, tag, blank, where, blank, help(2))
	switch {
	case len(most) <= high:
		return most
	case len(tag)+4 <= high:
		return slices.Concat([]welcomeLine{name}, tag, where, help(high-2-len(tag)))
	}
	return slices.Concat([]welcomeLine{name}, where, help(1))
}
