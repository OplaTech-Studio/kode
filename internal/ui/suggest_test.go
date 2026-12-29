package ui

import (
	"context"
	"strings"
	"testing"
	"time"
)

// offer has the box offer text, as after a turn, and returns the context its
// request ran in.
func (r *fullscreenRig) offer(text string) context.Context {
	asked := make(chan context.Context, 1)
	r.ed.Suggest(r.ctx, func(ctx context.Context) string {
		asked <- ctx
		return text
	})
	return <-asked
}

func (r *fullscreenRig) waitText(t *testing.T, text string) {
	t.Helper()
	r.waitScreen(t, text, func(rows []string) bool { return strings.Contains(strings.Join(rows, "\n"), text) })
}

func (r *fullscreenRig) offered() string {
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	return r.ed.suggested.text
}

func TestSuggestionIsTakenWithAKey(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]string{"tab": "\t", "right arrow": "\x1b[C"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 16)
			line := r.readLine()
			r.waitPrompt(t)
			r.offer("run the tests")
			r.waitText(t, "run the tests")
			r.typeKeys(t, key+" now\r")
			wantLine(t, line, "run the tests now")
			if got := r.offered(); got != "" {
				t.Errorf("%q is still offered", got)
			}
		})
	}
}

// Enter alone sends nothing, as the dim text is not the user's, and takes nothing away.
func TestEnterLeavesTheSuggestion(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 16)
	line := r.readLine()
	r.waitPrompt(t)
	r.offer("run the tests")
	r.waitText(t, "tab uses the suggested message")
	r.typeKeys(t, "\r\t\r")
	wantLine(t, line, "run the tests")
}

func TestSuggestionGoesWhenTheUserTypes(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	line := r.readLine()
	r.waitPrompt(t)
	r.offer("run the tests")
	r.waitText(t, "run the tests")
	r.typeKeys(t, "x\x7f\tno\r") // typed and erased: tab has nothing to take
	wantLine(t, line, "no")

	// A request under way ends, and its late answer is not shown.
	line = r.readLine()
	r.waitPrompt(t)
	ended := make(chan struct{})
	r.ed.Suggest(r.ctx, func(ctx context.Context) string {
		<-ctx.Done()
		close(ended)
		return "too late"
	})
	r.typeKeys(t, "y")
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("typing did not end the request")
	}
	r.typeKeys(t, "\r")
	wantLine(t, line, "y")
	if got := r.offered(); got != "" {
		t.Errorf("%q is offered after the user typed", got)
	}
}

// Tab must not put a suggestion over text it was never shown with: a queued
// message that comes back into the box, or an open search.
func TestSuggestionIsTakenOnlyWhereItShows(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	never := func(context.Context) string {
		t.Error("asked although the box is in use")
		return ""
	}
	r.typeKeys(t, "queued\r")
	r.waitText(t, editQueuedHint)
	r.typeKeys(t, "\x1b[A\x15") // its text erased, it is still being edited
	r.waitText(t, "enter drops the queued message")
	r.ed.Suggest(r.ctx, never)

	r = newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "\x12zzz")
	r.waitText(t, "esc to cancel")
	r.ed.Suggest(r.ctx, never)

	r = newFullscreenRig(t, 80, 16)
	line := r.readLine()
	r.waitPrompt(t)
	r.offer("run the tests")
	r.waitText(t, "run the tests")
	r.typeKeys(t, "\x7f") // nothing to erase: the suggestion goes from the screen too
	r.waitScreen(t, "no suggestion", func(rows []string) bool { return !strings.Contains(strings.Join(rows, "\n"), "run the tests") })
	r.typeKeys(t, "\tok\r")
	wantLine(t, line, "ok")
}

func TestNoSuggestionIsAskedForNextToText(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "half a mess")
	r.waitText(t, "half a mess")
	r.ed.Suggest(r.ctx, func(context.Context) string {
		t.Error("asked although the box holds text")
		return ""
	})
	line := r.readLine()
	r.waitPrompt(t)
	r.typeKeys(t, "age\r")
	wantLine(t, line, "half a message")
}
