package jsonrpc

import (
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const lastWordsBytes = 4 << 10

// LastWords is the end of what a server wrote to its stderr.
type LastWords struct {
	// Scrub hides secrets before the tail cut can split them.
	Scrub func(string) string

	mu   sync.Mutex
	text string
}

func (w *LastWords) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	combined := w.text + string(p)
	if w.Scrub != nil {
		combined = w.Scrub(combined)
	}
	w.text = textutil.TailUTF8(combined, lastWordsBytes)
	return len(p), nil
}

// Line is the last line with something in it.
func (w *LastWords) Line() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := strings.TrimSpace(w.text)
	return text[strings.LastIndexByte(text, '\n')+1:]
}
