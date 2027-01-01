// Package textutil holds string helpers shared by kode's packages. It is a
// foundation package: it imports only the standard library, so any package,
// low or high level, can use it without an import cycle.
package textutil

import (
	"strings"
	"unicode"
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
	return apart(s[:cut], s)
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
	return apart(s[start:], s)
}

// apart gives part memory of its own when it is a small one of whole: as a slice it would keep
// all of a long output for as long as somebody keeps the end of it.
func apart(part, whole string) string {
	if len(whole)-len(part) > 64<<10 {
		return strings.Clone(part)
	}
	return part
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

// EscapeClosingTag neutralizes any case-insensitive closing "</name" sequence
// so untrusted text cannot break out of a prompt XML fence tagged name. The
// slash of such a closing tag is escaped as `\/`, which reads as the same tag
// inside a prompt.
func EscapeClosingTag(text, name string) string {
	lowerTag := strings.ToLower(name)
	var b strings.Builder
	b.Grow(len(text))

	for i := 0; i < len(text); {
		if text[i] != '<' {
			b.WriteByte(text[i])
			i++
			continue
		}
		j := i + 1
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j < len(text) && text[j] == '/' {
			k := j + 1
			for k < len(text) && (text[k] == ' ' || text[k] == '\t') {
				k++
			}
			if k+len(lowerTag) <= len(text) && strings.EqualFold(text[k:k+len(lowerTag)], lowerTag) {
				b.WriteString(`<\/`)
				b.WriteString(text[j+1 : k+len(lowerTag)])
				i = k + len(lowerTag)
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

// SplitNormalizedLines splits s into lines after turning CRLF into LF and
// dropping one trailing newline, so a final newline does not make an empty
// last line. An empty s has no lines.
func SplitNormalizedLines(s string) []string {
	if s == "" {
		return nil
	}
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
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

// OneLine is s as one line of at most maxRunes, with single spaces and without what nobody
// sees and a model still reads: control and format characters (bidi controls, zero-width
// characters, BOM, soft hyphen) and the Unicode tag block. maxRunes of 0 is no limit.
func OneLine(s string, maxRunes int) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range s {
		if unseen(r) {
			if unicode.IsSpace(r) && !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	runes := []rune(cleaned)
	if maxRunes > 3 && len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return cleaned
}

// unseen reports runes that a user cannot see and a model still reads.
func unseen(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (r >= 0xE0000 && r <= 0xE007F)
}
