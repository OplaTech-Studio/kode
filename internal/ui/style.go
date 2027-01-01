// Package ui is the sole internal package permitted to render output to or read
// interactive input from the user's terminal. All repository- or server-sourced
// text passes through TermSafe before reaching terminal output.
package ui

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	sgrReset     = "\x1b[0m"
	sgrBold      = "\x1b[1m"
	sgrDim       = "\x1b[2m"
	sgrItalic    = "\x1b[3m"
	sgrStrike    = "\x1b[9m"
	sgrUnderline = "\x1b[4m"
	sgrRed       = "\x1b[31m"
	sgrGreen     = "\x1b[32m"
	sgrYellow    = "\x1b[33m"
	sgrMagenta   = "\x1b[35m"
	sgrCyan      = "\x1b[36m"
	sgrAccent    = "\x1b[38;2;94;219;184m"
	sgrBash      = "\x1b[38;5;211m" // bash mode's pink, as in Claude Code
	sgrPromptBg  = "\x1b[48;5;236;38;5;252m"
)

// Tone colors the prompt and the status line under it, so a permission mode
// that changes what runs without asking is visible at a glance.
type Tone uint8

const (
	ToneNormal Tone = iota
	ToneAccept      // edits are applied without asking
	TonePlan        // read-only planning
	ToneAuto        // edits and sandboxed commands run without asking
	ToneBypass      // everything runs without asking
)

// TermSafe escapes control characters (ESC, CR, BEL, DEL, C1 controls) and bidi
// controls while preserving newlines, tabs, and valid printable Unicode. Invalid
// UTF-8 bytes become U+FFFD, neutralizing raw 8-bit CSI sequences.
func TermSafe(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prev := rune(0)
	for _, r := range s {
		writeSafeRune(&b, prev, r)
		prev = r
	}
	return b.String()
}

// ClipOneLine folds each run of spaces, tabs, CR and LF in s into one space,
// applies TermSafe, trims the ends and, when maxRunes > 0, cuts the result to
// maxRunes runes ending in "…", with each escape whole or left out. Unlike
// SingleLineTermSafe it drops line breaks instead of escaping them, for
// summaries rather than exact values.
func ClipOneLine(s string, maxRunes int) string {
	var collapsed strings.Builder
	collapsed.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace {
				collapsed.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		collapsed.WriteRune(r)
	}
	text := strings.TrimFunc(collapsed.String(), func(r rune) bool { return unicode.IsSpace(r) && !unsafeRune(r) })
	safe := TermSafe(text)
	if maxRunes <= 0 || utf8.RuneCountInString(safe) <= maxRunes {
		return safe
	}
	// The cut goes through text and not through safe, where it could tear an escape.
	runes := []rune(text)
	for n := min(len(runes), maxRunes-1); ; n-- {
		if safe = TermSafe(string(runes[:n])); utf8.RuneCountInString(safe) < maxRunes {
			return safe + "…"
		}
	}
}

// unsafeRune reports runes that must not reach the terminal raw: C0 and C1
// controls other than newline and tab, the bidi marks, embeddings, overrides
// and isolates that reorder displayed text ("Trojan Source"), which could
// make a command shown for approval read differently from what runs, and
// the other invisible (default ignorable) code points, such as U+00AD, that
// terminals disagree on drawing.
func unsafeRune(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r < 0x7f:
		return r < 0x20
	case unicode.IsControl(r):
		return true
	case r == '\u061c' || r == '\u200e' || r == '\u200f':
		return true
	case r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
		return true
	}
	return r >= 0xad && defaultIgnorable(r)
}

// defaultIgnorable reports Unicode's Default_Ignorable_Code_Point, except the
// joiners and variation selectors that emoji and scripts are built of, which
// hiddenAfter judges by what they follow. The tags of the flags of England,
// Scotland and Wales can spell any text unseen, so they show as escapes.
func defaultIgnorable(r rune) bool {
	switch {
	case isJoiner(r), unicode.Is(unicode.Variation_Selector, r):
		return false
	case unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r):
		return true
	case unicode.Is(unicode.Cf, r):
		return !unicode.Is(unicode.Prepended_Concatenation_Mark, r) &&
			(r < 0xfff9 || r > 0xfffb) && (r < 0x13430 || r > 0x1343f)
	}
	return false
}

func isJoiner(r rune) bool { return r == '\u200c' || r == '\u200d' }

// hiddenAfter reports a joiner or variation selector that means nothing after
// prev: behind ASCII, or behind another of them. It draws nothing there, and a
// run of them can spell any text. Keycaps (1, U+FE0F, U+20E3) and a selector
// before a joiner, as in many emoji, are the uses that remain.
func hiddenAfter(prev, r rune) bool {
	selector := unicode.Is(unicode.Variation_Selector, r)
	switch {
	case !selector && !isJoiner(r):
		return false
	case prev < 0x80:
		return !selector || !strings.ContainsRune("0123456789#*", prev)
	case selector:
		return isJoiner(prev) || unicode.Is(unicode.Variation_Selector, prev)
	}
	return isJoiner(prev)
}

// writeSafeRune writes r, which follows prev (0 at the start), or its escape
// (\x1b, \u202e) when it is unsafe.
func writeSafeRune(b *strings.Builder, prev, r rune) {
	switch {
	case !unsafeRune(r) && !hiddenAfter(prev, r):
		b.WriteRune(r)
	case r <= 0xff:
		_, _ = fmt.Fprintf(b, `\x%02x`, r)
	default:
		_, _ = fmt.Fprintf(b, `\u%04x`, r)
	}
}

// Styles provides minimalist monochrome/diff ANSI helpers that honor NO_COLOR
// and always sanitize untrusted content before wrapping SGR attributes.
type Styles struct {
	noColor bool
}

// NewStyles constructs a Styles helper. When noColor is true, all ANSI codes are omitted.
func NewStyles(noColor bool) Styles {
	return Styles{noColor: noColor}
}

// NoColor reports whether ANSI SGR styling is disabled.
func (s Styles) NoColor() bool { return s.noColor }

// Plain returns s sanitized for terminal display without SGR codes.
func (s Styles) Plain(text string) string {
	return TermSafe(text)
}

// Dim styles secondary metadata (tool status, thinking, token counts, hints).
func (s Styles) Dim(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrDim + safe + sgrReset
}

// Accent draws text in kode's mint accent (the axolotl's gills), used for the
// welcome box border and answer markers.
func (s Styles) Accent(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrAccent + safe + sgrReset
}

// Italic styles italicized markdown spans and blockquotes.
func (s Styles) Italic(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrItalic + safe + sgrReset
}

// Warn styles warnings and caution markers in yellow.
func (s Styles) Warn(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrYellow + safe + sgrReset
}

// Code styles inline code spans in subtle cyan.
func (s Styles) Code(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrCyan + safe + sgrReset
}

// UserPrompt styles a submitted user prompt line with a high-contrast dark-gray
// shade readable on both dark and light terminal themes.
func (s Styles) UserPrompt(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrPromptBg + safe + sgrReset
}

// Bold emphasizes active headings or selected menu items.
func (s Styles) Bold(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrBold + safe + sgrReset
}

// DiffAdd styles added diff lines in subtle green.
func (s Styles) DiffAdd(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrGreen + safe + sgrReset
}

// DiffDel styles removed diff lines in subtle red.
func (s Styles) DiffDel(text string) string {
	safe := TermSafe(text)
	if s.noColor || safe == "" {
		return safe
	}
	return sgrRed + safe + sgrReset
}

// toneCode returns the SGR that starts tone, or "" for the normal tone and NO_COLOR.
func (s Styles) toneCode(t Tone) string {
	if s.noColor {
		return ""
	}
	switch t {
	case ToneAccept:
		return sgrMagenta
	case TonePlan:
		return sgrCyan
	case ToneAuto:
		return sgrYellow
	case ToneBypass:
		return sgrRed
	}
	return ""
}

// Status styles the hint under the input line: in the tone's color, or dim
// for the normal tone.
func (s Styles) Status(text string, t Tone) string {
	code := s.toneCode(t)
	safe := TermSafe(text)
	if code == "" || safe == "" {
		return s.Dim(text)
	}
	return code + safe + sgrReset
}
