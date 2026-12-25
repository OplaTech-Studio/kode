package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

// A model that is stuck never ends its answer: kode does, keeps what came
// before, and hangs up so that the server stops too.
func TestStreamChatStopsAModelThatRepeatsItself(t *testing.T) {
	t.Parallel()
	const loop = "I'll output the tool call. I'll output. Đây. I'll output the tool call. I'll output. Done. "
	for field, before := range map[string]string{"content": "Two facts to save.\n\n", "reasoning_content": "Which one first? "} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			srv, hungUp := stuckModel(field, before, loop)
			t.Cleanup(srv.Close)
			client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
			shown := 0
			resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}},
				func(ev llm.StreamEvent) error { shown += len(ev.TextDelta) + len(ev.ReasoningDelta); return nil })
			if err != nil || resp.FinishReason != llm.FinishRepeated {
				t.Fatalf("answer = %q, %v, want one cut for repeating", resp.FinishReason, err)
			}
			got := resp.Message.Content + resp.Message.ReasoningContent
			if !strings.HasPrefix(got, before) || strings.Count(got, "Done.") > 1 || len(got) > len(before)+len(loop)+4 {
				t.Errorf("kept %d bytes: %q, want the text and the passage once", len(got), got)
			}
			if shown > 8<<10 {
				t.Errorf("%d bytes were shown before the stop", shown)
			}
			select {
			case <-hungUp:
			case <-time.After(5 * time.Second):
				t.Error("the server still sends")
			}
		})
	}
}

// One wrote the same two arguments of a call until its output limit. The call is
// cut, so it gets an error for an answer and the model another try.
func TestStreamChatStopsACallThatRepeatsItself(t *testing.T) {
	t.Parallel()
	const loop = `"url": "http://127.0.0.1:8766/test.html", "new_tab": false, `
	srv, hungUp := stuckModel(`tool_calls":[{"index":0,"id":"c1","function":{"name":"browser_open","arguments`, "{", loop)
	t.Cleanup(srv.Close)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
	if err != nil || resp.FinishReason != "length" || len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("answer = %+v, %v, want one cut call", resp, err)
	}
	if got := resp.Message.ToolCalls[0].Arguments; !strings.HasPrefix(got, "{"+loop[:40]) || len(got) > len(loop)+2 || json.Valid([]byte(got)) {
		t.Errorf("arguments = %q, want them once", got)
	}
	select {
	case <-hungUp:
	case <-time.After(5 * time.Second):
		t.Error("the server still sends")
	}
}

// stuckModel serves an answer that says before and then loop for ever, a few
// bytes at a time. The channel closes when the client has hung up.
func stuckModel(field, before, loop string) (*httptest.Server, <-chan struct{}) {
	hungUp := make(chan struct{})
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(hungUp)
		w.Header().Set("Content-Type", "text/event-stream")
		for rest := []rune(before); r.Context().Err() == nil; {
			n := min(7, len(rest)) // tokens end anywhere in the passage
			text, _ := json.Marshal(string(rest[:n]))
			end := ""
			if strings.Contains(field, "tool_calls") {
				end = "}}]"
			}
			if _, err := io.WriteString(w, `data: {"choices":[{"delta":{"`+field+`":`+string(text)+end+"}}]}\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			if rest = rest[n:]; len(rest) == 0 {
				rest = []rune(loop)
			}
		}
	})), hungUp
}

// Long regular text is no loop.
func TestStreamChatKeepsLongRegularAnswers(t *testing.T) {
	t.Parallel()
	var rows, list strings.Builder
	for i := range 400 {
		rows.WriteString("| item | " + strings.Repeat("x", i%7) + " | " + strconv.Itoa(i) + " |\n")
		list.WriteString("- [ ] Check the module and run its tests (" + strconv.Itoa(i*37) + ")\n")
	}
	for name, text := range map[string]string{
		"table": rows.String(), "list": list.String(),
		"a rule and a short pattern": strings.Repeat("=", 2000) + "\n" + strings.Repeat("ab ", 600) + "\nend",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for rest := text; rest != ""; {
				n := min(50, len(rest))
				chunk, _ := json.Marshal(rest[:n])
				_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":`+string(chunk)+"}}]}\n\n")
				rest = rest[n:]
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		client := openai.NewClient(openai.Options{BaseURL: srv.URL, HTTPClient: httpclient.New()})
		resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
		srv.Close()
		if err != nil || resp.FinishReason != "stop" || resp.Message.Content != text {
			t.Errorf("%s: %d of %d bytes, %q, %v", name, len(resp.Message.Content), len(text), resp.FinishReason, err)
		}
	}
}
