package ui

import "strings"

// CodeBlock is a block of code in an answer, as the model wrote it.
type CodeBlock struct{ Lang, Code string }

// CodeBlocks are the blocks of code between fences in Markdown, including
// those inside block quotes.
func CodeBlocks(markdown string) []CodeBlock {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []CodeBlock
	for at := 0; at < len(lines); {
		depth, line, _ := parseQuotePrefix(lines[at], maxQuoteDepth)
		ch, n, lang, ok := parseOpeningFence(line)
		if !ok {
			at++
			continue
		}
		var code []string
		if code, at, _ = fencedLinesAt(lines, at, ch, n, depth); strings.TrimSpace(strings.Join(code, "")) != "" {
			out = append(out, CodeBlock{Lang: lang, Code: strings.Join(code, "\n")})
		}
	}
	return out
}

// fencedLines are the lines of the block whose fence of n times ch is line at, less the
// blanks before that fence, and the first line after the block.
func fencedLines(lines []string, at int, ch byte, n int) (code []string, next int, closed bool) {
	return fencedLinesAt(lines, at, ch, n, 0)
}

func fencedLinesAt(lines []string, at int, ch byte, n, quoteDepth int) (code []string, next int, closed bool) {
	_, openLine, _ := parseQuotePrefix(lines[at], quoteDepth)
	strip := leadingSpaces(openLine)
	for next = at + 1; next < len(lines) && !closed; next++ {
		d, inner, _ := parseQuotePrefix(lines[next], quoteDepth)
		if d < quoteDepth {
			return code, next, false
		}
		if closed = isClosingFence(inner, ch, n); !closed {
			code = append(code, inner[min(strip, leadingSpaces(inner)):])
		}
	}
	return code, next, closed
}
