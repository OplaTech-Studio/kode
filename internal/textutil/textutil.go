// Package textutil holds string helpers shared by kode's packages. It is a
// foundation package: it imports only the standard library, so any package,
// low or high level, can use it without an import cycle.
package textutil

import (
	"strings"
	"unicode/utf8"
)

// TruncateUTF8 cuts s to at most maxBytes bytes without splitting a UTF-8
// sequence, so the result may be a few bytes shorter than maxBytes. It adds
// no ellipsis; callers that want one append it. A maxBytes of zero or less
// gives "".
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Cut returns s when it has at most maxBytes, and otherwise its beginning with
// mark after it.
func Cut(s string, maxBytes int, mark string) string {
	if len(s) <= maxBytes {
		return s
	}
	return TruncateUTF8(s, maxBytes) + mark
}

// TailUTF8 keeps at most the last maxBytes bytes of s without splitting a
// UTF-8 sequence, so the result may be a few bytes shorter than maxBytes. It
// adds no ellipsis; callers that want one prepend it. A maxBytes of zero or
// less gives "".
func TailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// CutRune returns how many bytes at the end of b are the beginning of a
// character whose rest is still to come.
func CutRune(b []byte) int {
	for back := 1; back < utf8.UTFMax && back <= len(b); back++ {
		tail := b[len(b)-back:]
		if !utf8.RuneStart(tail[0]) {
			continue // in the middle of a character
		}
		if utf8.FullRune(tail) {
			return 0
		}
		return back
	}
	return 0
}

// EscapeTag replaces the "<" of every opening or closing tag called name in s,
// so that s cannot end, or seem to begin, a block that is marked with that tag.
func EscapeTag(s, name string) string {
	var b strings.Builder
	b.Grow(len(s))
	for {
		before, rest, found := strings.Cut(s, "<")
		b.WriteString(before)
		if !found {
			return b.String()
		}
		tag := strings.TrimLeft(rest, " \t\r\n/")
		if len(tag) >= len(name) && strings.EqualFold(tag[:len(name)], name) {
			b.WriteString("&lt;")
		} else {
			b.WriteByte('<')
		}
		s = rest
	}
}

// CodeFence is the line of backticks that opens and closes a Markdown code
// block around code: longer than any run of backticks in it.
func CodeFence(code string) string {
	longest, run := 2, 0
	for i := range len(code) {
		if code[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", longest+1)
}
