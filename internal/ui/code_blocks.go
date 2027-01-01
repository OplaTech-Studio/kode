package ui

import "strings"

// CodeBlock is a block of code in an answer, as the model wrote it.
type CodeBlock struct{ Lang, Code string }

// CodeBlocks are the blocks of code between fences in Markdown.
func CodeBlocks(markdown string) []CodeBlock {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []CodeBlock
	for at := 0; at < len(lines); {
		ch, n, lang, ok := parseOpeningFence(lines[at])
		if !ok {
			at++
			continue
		}
		var code []string
		if code, at, _ = fencedLines(lines, at, ch, n); strings.TrimSpace(strings.Join(code, "")) != "" {
			out = append(out, CodeBlock{Lang: lang, Code: strings.Join(code, "\n")})
		}
	}
	return out
}

// fencedLines are the lines of the block whose fence of n times ch is line at, less the
// blanks before that fence, and the first line after the block.
func fencedLines(lines []string, at int, ch byte, n int) (code []string, next int, closed bool) {
	strip := leadingSpaces(lines[at])
	for next = at + 1; next < len(lines) && !closed; next++ {
		if closed = isClosingFence(lines[next], ch, n); !closed {
			code = append(code, lines[next][min(strip, leadingSpaces(lines[next])):])
		}
	}
	return code, next, closed
}
