package jsonrpc

import (
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const lastWordsBytes = 4 << 10

// LastWords is the end of what a server wrote to its stderr.
type LastWords struct {
	mu   sync.Mutex
	text string
}

func (w *LastWords) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text = textutil.TailUTF8(w.text+string(p), lastWordsBytes)
	return len(p), nil
}

// Line is the last line with something in it.
func (w *LastWords) Line() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := strings.TrimSpace(w.text)
	return text[strings.LastIndexByte(text, '\n')+1:]
}
