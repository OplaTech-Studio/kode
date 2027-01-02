package tools

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

// unreadable says what a file of size bytes with a NUL in data, its start, is.
func unreadable(data []byte, size int64) string {
	for mark, name := range map[string]string{"\xff\xfe": "UTF-16LE", "\xfe\xff": "UTF-16BE"} {
		if bytes.HasPrefix(data, []byte(mark)) {
			return fmt.Sprintf("text in UTF-16 (%d bytes), which kode does not read itself: iconv -f UTF-16 -t UTF-8 in a command shows it, and what is changed in it has to go back as %s with its byte order mark", size, name)
		}
	}
	return fmt.Sprintf("binary file (%d bytes)", size)
}

// inOtherEncoding reports whether content is text in an encoding of before UTF-8, such as
// Windows-1258: of its bytes beyond ASCII, most are no UTF-8. A UTF-8 text with a damaged
// place is none.
func inOtherEncoding(content string) bool {
	if utf8.ValidString(content) {
		return false
	}
	letters, others := 0, 0
	for _, r := range content { // U+FFFD for each byte that is none
		switch {
		case r == utf8.RuneError:
			others++
		case r >= utf8.RuneSelf:
			letters++
		}
	}
	return others > letters
}

func beyondASCII(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf })
}

// otherEncodingNote comes with the lines of such a file.
const otherEncodingNote = "\n[this file is not in UTF-8, and each \ufffd stands for a character that cannot be shown; iconv -f with its encoding, such as WINDOWS-1252 or WINDOWS-1258, shows them]"

// wouldMixEncodings refuses to write text with characters beyond ASCII into a file in another
// encoding. They would be wrong there, and what was read of the file has lost its own.
func wouldMixEncodings(relPath, before string, texts ...string) *CallOutput {
	if !beyondASCII(strings.Join(texts, "")) || !inOtherEncoding(before) {
		return nil
	}
	return &CallOutput{
		Content: relPath + " is not in UTF-8, so its characters beyond ASCII cannot be matched, and new ones would be written wrong. Nothing was changed. " +
			"edit_file can change text that is all ASCII; for the rest use a command that reads and writes the file in its own encoding, such as python3 with open(..., encoding=\"cp1258\", newline=\"\"). Turn the file into UTF-8 only if the user wants that.",
		IsError: true,
	}
}
