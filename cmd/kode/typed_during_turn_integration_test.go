//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// busyModel reads a file with its first answer, and holds that answer until
// release is closed. It keeps what it was sent.
type busyModel struct {
	mu      sync.Mutex
	asked   chan struct{}
	release chan struct{}
	seen    [][]string // the texts of each request, each begun by its role
}

func (m *busyModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost { // /doctor asks what models there are
		http.NotFound(w, r)
		return
	}
	var req struct {
		Messages []struct{ Role, Content string }
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var texts []string
	for _, msg := range req.Messages {
		texts = append(texts, msg.Role+": "+msg.Content)
	}
	m.mu.Lock()
	m.seen = append(m.seen, texts)
	first := len(m.seen) == 1
	m.mu.Unlock()
	last := texts[len(texts)-1]
	delta := `{"content":"all is done"}`
	switch {
	case first:
		close(m.asked)
		<-m.release
		delta = `{"tool_calls":[` + toolCallJSON(0, "read_file", map[string]string{"path": "README.md"}) + `]}`
	case strings.Contains(last, ui.SentOnHeader):
		delta = `{"content":"nothing is left"}`
	case strings.Contains(last, "how far are you"):
		delta = `{"content":"half way through"}`
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+`,"finish_reason":"stop"}]}`+"\n\n"+
		`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5}}`+"\n\ndata: [DONE]\n\n")
}

// What the user types while kode works goes in at the next step, with the files
// that it names. /btw, and every command that only shows something, is answered at
// once and beside the work.
func TestWhatIsTypedDuringATurnGoesIntoIt(t *testing.T) {
	t.Parallel()
	model := &busyModel{asked: make(chan struct{}), release: make(chan struct{})}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	goOn := sync.OnceFunc(func() { close(model.release) })
	t.Cleanup(goOn) // or the server waits for the first request when the test fails
	r := newChangesRigWith(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	put(t, r.repo, "names.txt", "short names only\n", 0o644)
	home := r.app.Workspace.HomeDir
	_ = r.app.Close()

	k := startKode(t, home, r.repo)
	k.say("write the shop")
	<-model.asked
	k.say("/btw how far are you?")
	k.sees("half way through")
	for _, c := range [][2]string{
		{"/btw", "/btw how far are you?"}, {"/cost", "session usage"}, {"/doctor", "kode diagnostics:"}, {"/tasks", "no todos"},
		{"/mcp", "MCP servers"},
	} {
		k.say(c[0])
		k.sees(c[1])
	}
	k.say("/permissions") // opens its list beside the work, and esc gives the keys back
	k.sees("to switch")
	// Esc and a letter that the program reads at once are alt and that letter, so the box has to be
	// there again first.
	boxes := strings.Count(k.out.String(), "(shift+tab to cycle)")
	k.presses("\x1b")
	k.seesAgain("(shift+tab to cycle)", boxes+1)
	k.say("mind the names @names.txt ")
	k.sees("queued: mind the names @names.txt")
	goOn()
	k.sees("Read names.txt")
	k.sees("all is done")
	k.sees("nothing is left")
	k.quit()

	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.seen) != 4 {
		t.Fatalf("%d requests, want the first step, the question beside it, the second step and whether the work goes on", len(model.seen))
	}
	step := model.seen[2]
	i := slices.IndexFunc(step, func(m string) bool {
		return strings.HasPrefix(m, "user: ") && strings.Contains(m, "mind the names") && strings.Contains(m, "short names only")
	})
	if i < 0 || !strings.HasPrefix(step[i-1], "tool: ") {
		t.Errorf("the message with its file does not follow the result of the first step: %q", step)
	}
	if slices.ContainsFunc(step, func(m string) bool { return strings.Contains(m, "how far are you") }) {
		t.Error("the question beside the work went into it")
	}
}
