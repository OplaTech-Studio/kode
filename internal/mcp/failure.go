package mcp

// Why a server did not come up, for the user who has written it into a file.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	lastWordsBytes = 4 << 10
	maxShownWords  = 120
)

// lastWords is the end of what a server wrote to its stderr.
type lastWords struct {
	mu   sync.Mutex
	text string
}

func (w *lastWords) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text = textutil.TailUTF8(w.text+string(p), lastWordsBytes)
	return len(p), nil
}

// line is the last line with something in it.
func (w *lastWords) line() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := strings.TrimSpace(w.text)
	return text[strings.LastIndexByte(text, '\n')+1:]
}

// file is where the servers of s are written down.
func (s ServerSource) file() string {
	switch s {
	case SourceProjectYAML:
		return ".kode.yaml"
	case SourceProjectJSON:
		return ".mcp.json"
	}
	return "~/.kode/config.yaml"
}

// checkProgram says what is wrong with the program at path, which is written as command.
func checkProgram(path, command string, source ServerSource) error {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("there is no program %s · check its command in %s", command, source.file())
	case err == nil && info.IsDir():
		return fmt.Errorf("%s is a folder, not a program · check its command in %s", command, source.file())
	case err == nil && info.Mode()&0o111 == 0:
		return fmt.Errorf("the file %s is not marked as a program · chmod +x makes it one, or check its command in %s", command, source.file())
	}
	return nil // what else there is, its start tells
}

// programEnded reports whether err is what a call to a program gets that is gone.
func programEnded(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed)
}

// whyEnded is how the program behind c ended, for after Close.
func (c *stdioClient) whyEnded() string {
	why := "its program ended before it answered"
	if noise := c.noise.Load(); noise != nil && !c.heard.Load() {
		why = "its program ended, and what it printed is no MCP message: " + ui.ClipOneLine(*noise, maxShownWords)
	}
	if p, ok := c.transport.(*stdioProcTransport); ok {
		why += p.lastWords()
	}
	return why
}

// whyDown words err, with which srv did not come up. client is closed, and nil when its
// program was never started.
func whyDown(srv *managedServer, client rpcConn, err error) string {
	why, check := ui.FormatError(err.Error()), ""
	local, isLocal := client.(*stdioClient)
	if isLocal {
		check = " · check its command in " + srv.source.file()
	}
	switch {
	case isLocal && programEnded(err):
		why = local.whyEnded()
	case errors.Is(err, errOnlyNoise):
		why = "it prints text that is no MCP message: " + ui.ClipOneLine(*local.noise.Load(), maxShownWords)
		check += "; if it only starts slowly, give it a timeout there"
	case errors.Is(err, context.DeadlineExceeded):
		why = fmt.Sprintf("it did not answer within %s", srv.cfg.EffectiveTimeout())
		if isLocal && local.noise.Load() != nil {
			why += "; it printed other text than MCP messages: " + ui.ClipOneLine(*local.noise.Load(), maxShownWords)
		}
	case errors.As(err, new(addressError)):
		check = " · check its url in " + srv.source.file()
		if strings.HasSuffix(strings.TrimRight(srv.cfg.URL, "/"), "/sse") {
			check = " · /sse is often the older protocol; kode needs the address for Streamable HTTP, often /mcp" + check
		}
	default:
		check = ""
	}
	if client != nil && srv.offline() { // it may have failed for that
		check += " · it has no network; if it needs that: /mcp network " + srv.name
	}
	return why + check
}
