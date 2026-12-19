// Package textutil holds string helpers shared by kode's packages. It is a
// foundation package: it imports only the standard library, so any package,
// low or high level, can use it without an import cycle.
package textutil

import "unicode/utf8"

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
