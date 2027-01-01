package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTheFileOfATopic(t *testing.T) {
	t.Parallel()
	for topic, want := range map[string]string{
		"Softmax":                             "study/softmax.md",
		"đạo hàm & gradient, từ đầu":          "study/đạo-hàm-gradient-từ-đầu.md",
		"../../etc/passwd":                    "study/etc-passwd.md",
		"???":                                 "study/notes.md",
		strings.Repeat("a very long one ", 9): "study/a-very-long-one-a-very-long-one-a-very-long-one-a-very-long.md",
	} {
		if got := studyFile(topic); got != want {
			t.Errorf("%q is kept in %q, want %q", topic, got, want)
		}
	}
}

// What the model was told holds until the user ends it, whatever becomes of the conversation.
func TestStudyingGoesOnUntilItIsEnded(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	instance.Workspace.ProjectStateDir, instance.Workspace.WorktreeRoot = t.TempDir(), t.TempDir()
	session, history := "one", []llm.Message(nil)
	open := func() *study {
		return &study{app: instance, session: func() string { return session }, history: func() []llm.Message { return history }}
	}
	s := open()
	if got := s.before("hello"); got != "hello" || s.footer() != "" {
		t.Errorf("without a topic the message is %q, the footer %q", got, s.footer())
	}
	res, err := s.command(t.Context(), "softmax by hand")
	if err != nil || !strings.Contains(res.AgentPrompt, "softmax by hand") || !strings.Contains(res.AgentPrompt, "study/softmax-by-hand.md") {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := s.before(res.AgentPrompt); got != res.AgentPrompt {
		t.Error("the model is told twice at the beginning")
	}
	history = []llm.Message{{Role: llm.RoleUser, Content: res.AgentPrompt}}
	if got := s.before("0.7?"); got != "0.7?" {
		t.Errorf("the model is told again: %q", got)
	}
	cut := strings.Replace(res.AgentPrompt, studyRules, "[kode left out the middle of this message]", 1)
	history = []llm.Message{{Role: llm.RoleUser, Content: "a summary of it, and this: " + cut}}
	s = open() // as /resume does
	if got := s.before("0.7?"); !strings.Contains(got, studyRules) || strings.Contains(got, "where I stand") || ui.TypedText(got) != "0.7?" {
		t.Errorf("after a summary the model hears only %q", got)
	}
	if !strings.Contains(s.footer(), "softmax by hand (/study stop)") {
		t.Errorf("the footer is %q", s.footer())
	}
	session = "another"
	if got := s.before("hello"); got != "hello" {
		t.Errorf("another conversation studies too: %q", got)
	}
	if s.goesAlong("one"); !strings.Contains(s.footer(), "softmax by hand") {
		t.Errorf("a copy of the conversation does not study: %q", s.footer())
	}
	history = nil
	if s.wentBack(); s.footer() != "" {
		t.Errorf("before it began it is there already: %q", s.footer())
	}
}

// It ends with the file, which the model writes unless it has just done so.
func TestStudyingEndsWithItsFile(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	instance.Workspace.ProjectStateDir, instance.Workspace.WorktreeRoot = t.TempDir(), t.TempDir()
	open := func() *study {
		return &study{app: instance, session: func() string { return "one" }, history: func() []llm.Message { return nil }}
	}
	s := open()
	if _, err := s.command(t.Context(), "softmax by hand"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(instance.Workspace.WorktreeRoot, "study", "softmax-by-hand.md")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	s.before("I stop")
	if err := instance.Todos.SetMainItems([]ui.TodoItem{{ID: "1", Content: "softmax of two numbers", Status: "in_progress"}}); err != nil {
		t.Fatal(err)
	}
	res, err := s.command(t.Context(), "stop")
	if err != nil || !strings.Contains(res.AgentPrompt, "Write down in study/softmax-by-hand.md") {
		t.Errorf("the end without a new file: %+v, %v", res, err)
	}
	if open().footer() != "" {
		t.Error("it goes on when the conversation is opened again")
	}
	if left := instance.Todos.MainItems(); len(left) != 0 {
		t.Errorf("the list of the lesson still stands there: %+v", left)
	}
	if res, err = s.command(t.Context(), "softmax by hand"); err != nil || !strings.Contains(res.AgentPrompt, "from last time: what it says now is right") {
		t.Errorf("the next time begins without the file: %+v, %v", res, err)
	}
	s.before("enough")
	now := time.Now().Add(time.Second)
	if err := os.Chtimes(file, now, now); err != nil {
		t.Fatal(err)
	}
	if res, err = s.command(t.Context(), "stop"); err != nil || res.AgentPrompt != "" || !strings.Contains(res.Output, "says how far you are") {
		t.Errorf("the end with a new file: %+v, %v", res, err)
	}
	if got := s.before("what is a norm?"); !strings.Contains(got, "has ended /study") || ui.TypedText(got) != "what is a norm?" {
		t.Errorf("the model does not hear that it is over: %q", got)
	}
	if got := s.before("and then?"); got != "and then?" {
		t.Errorf("it hears that twice: %q", got)
	}
	if _, err = s.command(t.Context(), "stop"); err == nil {
		t.Error("nothing ends twice")
	}
}

// What the user has shown of one topic is written down before the next one begins.
func TestANewTopicKeepsTheOldOne(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	instance.Workspace.ProjectStateDir, instance.Workspace.WorktreeRoot = t.TempDir(), t.TempDir()
	s := &study{app: instance, session: func() string { return "one" }, history: func() []llm.Message { return nil }}
	for _, step := range []struct{ topic, says, tells string }{
		{"softmax", "", ""},
		{"Softmax", "", ""}, // the same file
		{"gradient descent", "Softmax ends here, and study/softmax.md keeps how far you are", "write down in study/softmax.md how far I am"},
	} {
		res, err := s.command(t.Context(), step.topic)
		if err != nil || !strings.Contains(res.AgentPrompt, goalOf(step.topic)) {
			t.Fatalf("%s: %+v, %v", step.topic, res, err)
		}
		if first, _, _ := strings.Cut(res.Output, "\n"); step.says != "" && first != step.says || step.says == "" && strings.Contains(res.Output, "ends here") {
			t.Errorf("%s: it says %q", step.topic, res.Output)
		}
		if strings.Contains(res.AgentPrompt, "write down in") != (step.tells != "") || !strings.Contains(res.AgentPrompt, step.tells) {
			t.Errorf("%s: the model is told %q", step.topic, res.AgentPrompt)
		}
	}
}

// A user asks to be taught, and the screen shows what they have asked for and not what kode says to
// the model for it.
func TestTheUserIsTaught(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	told := 0
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(last, studyHolds) {
			told++
			return "", "What is the softmax of 0 and 0?"
		}
		return "", "Right."
	})
	send, out, end := r.open("")
	send("/study softmax\r")
	waitForPlain(t, out, "What is the softmax of 0 and 0?")
	waitForPlain(t, out, "study: softmax (/study stop)")
	send("one half each\r")
	waitForPlain(t, out, "Right.")
	end()
	mu.Lock()
	defer mu.Unlock()
	if told != 1 {
		t.Errorf("the model was told %d times how studying goes", told)
	}
}
