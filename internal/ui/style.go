// Package ui is the sole internal package permitted to render output to or read
// interactive input from the user's terminal. All repository- or server-sourced
// text passes through TermSafe before reaching terminal output.
package ui

import (
	"fmt"
	"strings"
	"unicode"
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
)

// TermSafe escapes control characters (ESC, CR, BEL, DEL, C1 controls) and bidi
// controls while preserving newlines, tabs, and valid printable Unicode. Invalid
// UTF-8 bytes become U+FFFD, neutralizing raw 8-bit CSI sequences.
func TermSafe(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		writeSafeRune(&b, r)
	}
	return b.String()
}

// ClipOneLine folds each run of spaces, tabs, CR and LF in s into one space,
// applies TermSafe, trims the ends and, when maxRunes > 0, cuts the result to
// maxRunes runes ending in "…". Unlike SingleLineTermSafe it drops line breaks
// instead of escaping them, for summaries rather than exact values.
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
	safe := strings.TrimSpace(TermSafe(collapsed.String()))
	if maxRunes > 0 {
		if runes := []rune(safe); len(runes) > maxRunes {
			return string(runes[:maxRunes-1]) + "…"
		}
	}
	return safe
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
// joiners, variation selectors and tags that emoji and scripts are built of,
// which are part of the grapheme before them.
func defaultIgnorable(r rune) bool {
	switch {
	case r == '\u200c' || r == '\u200d',
		unicode.Is(unicode.Variation_Selector, r),
		r >= 0xe0020 && r <= 0xe007f:
		return false
	case unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r):
		return true
	case unicode.Is(unicode.Cf, r):
		return !unicode.Is(unicode.Prepended_Concatenation_Mark, r) &&
			(r < 0xfff9 || r > 0xfffb) && (r < 0x13430 || r > 0x1343f)
	}
	return false
}

// writeSafeRune writes r, or its escape (\x1b, \u202e) when it is unsafe.
func writeSafeRune(b *strings.Builder, r rune) {
	switch {
	case !unsafeRune(r):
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
