package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The user works in a notebook beside kode. The model hears with the next message which
// cells are others, once, and nothing while nothing changes, also in a conversation that is
// opened again and in a message sent into a running turn.
func TestTheModelHearsWhatSomebodyElseChanged(t *testing.T) {
	t.Parallel()
	const before = `{"cells":[{"cell_type":"code","id":"aa","source":["x = 1"],"outputs":[]},{"cell_type":"code","id":"bb","source":["y = 2"],"outputs":[]}],"nbformat":4,"nbformat_minor":5}`
	waits := make(chan struct{})
	release := sync.OnceFunc(func() { close(waits) })
	r := newSwarmRig(t, "fullscreen", func(_, last string) (calls, text string) {
		switch {
		case strings.HasSuffix(last, "read my notebook"):
			return toolCallJSON(0, "read_file", map[string]any{"path": "lab.ipynb"}), ""
		case strings.HasSuffix(last, "think about it"):
			<-waits
			return toolCallJSON(0, "glob", map[string]any{"pattern": "*.ipynb"}), ""
		}
		return "", "fine"
	})
	t.Cleanup(release)
	lab := filepath.Join(r.dir, "lab.ipynb")
	save := func(was, is string) {
		t.Helper()
		content, err := os.ReadFile(lab)
		if err == nil {
			err = os.WriteFile(lab, []byte(strings.Replace(string(content), was, is, 1)), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(lab, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	// hears sends a message and checks what the model got with it.
	asked := 0
	hears := func(send func(string), message string, requests int, want string) {
		t.Helper()
		send(message + "\r")
		asked += requests
		got := r.model.wait(t, "lead", asked)[asked-requests].last
		if line, _, _ := strings.Cut(got, "\n</files_changed>"); want != "" && !strings.HasSuffix(line, "\n"+want) || want == "" && got != message {
			t.Errorf("with %q the model got\n%s\nwant %q", message, got, want)
		}
		if !strings.HasSuffix(got, message) {
			t.Errorf("the message %q is not at the end of\n%s", message, got)
		}
	}

	send, out, end := r.open("")
	hears(send, "read my notebook", 2, "")
	waitForPlain(t, out, "fine")
	hears(send, "go on", 1, "")
	save("y = 2", "y = 20")
	hears(send, "what now", 1, "lab.ipynb: changed cell 2 (id bb)")
	waitForPlain(t, out, "told the model: lab.ipynb, changed cell 2")
	save("y = 20", "y = 21")
	hears(send, "and again", 1, "lab.ipynb: changed cell 2 (id bb)")
	hears(send, "and now", 1, "")

	send("think about it\r")
	asked++
	r.model.wait(t, "lead", asked)
	save("x = 1", "x = 10")
	send("is it right\r")
	waitForPlain(t, out, "sending at the next step")
	release()
	got := r.model.wait(t, "lead", asked+1)
	if at := slices.IndexFunc(got, func(m modelRequest) bool { return strings.HasSuffix(m.last, "is it right") }); at < 0 || !strings.Contains(got[at].last, "lab.ipynb: changed cell 1 (id aa)\n") {
		t.Errorf("the message into the turn came as %+v", got[asked:])
	}
	end()

	save("x = 10", "x = 100")
	asked = len(r.model.requests("lead"))
	send, _, end = r.open("latest")
	hears(send, "good morning", 1, "lab.ipynb: changed cell 1 (id aa)")
	hears(send, "go on", 1, "")
	end()
	if strings.Contains(plainOutput(out.String()), "files_changed") {
		t.Error("the user sees the block")
	}
}

// A rule that the user writes beside kode counts from their next message on.
func TestARuleWrittenBesideKodeIsHeard(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "fullscreen", func(_, _ string) (calls, text string) { return "", "fine" })
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(r.dir, "AGENTS.md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("- short answers\n")
	send, out, end := r.open("")
	defer end()
	send("hello\r")
	r.model.wait(t, "lead", 1)
	write("- short answers\n- in Vietnamese\n")
	send("go on\r")
	got := r.model.wait(t, "lead", 2)
	if got[0].last != "hello" || !strings.Contains(got[1].last, "\nAGENTS.md: new lines from line 2 on. It has the rules for this folder") {
		t.Errorf("the model got %q, then %q", got[0].last, got[1].last)
	}
	waitForPlain(t, out, "told the model: AGENTS.md, new lines from line 2 on")
}

func TestTheUserReadsWhichFilesTheModelWasToldOf(t *testing.T) {
	t.Parallel()
	for want, files := range map[string][]string{
		"told the model: lab.ipynb, changed cell 2":          {"lab.ipynb, changed cell 2"},
		"told the model: a, deleted; b, changed line 1":      {"a, deleted", "b, changed line 1"},
		"told the model: a, deleted; b; c; and 2 more files": {"a, deleted", "b", "c", "d", "e"},
		"told the model: a, deleted; b; c; and 1 more file":  {"a, deleted", "b", "c", "d"},
	} {
		if got := toldOfFiles(files); got != want {
			t.Errorf("%q: %q, want %q", files, got, want)
		}
	}
}

// The process in the background reads the conversation from the disk. What changed before
// the move has to be in it, and is told no second time.
func TestABackgroundSessionHearsWhatChangedBeforeTheMove(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	notes := filepath.Join(r.repo, "notes.txt")
	save := func(text string) {
		t.Helper()
		if err := os.WriteFile(notes, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	save("one\ntwo\n")
	s := r.open()
	s.send("remember notes.txt\r")
	waitForOutput(t, s.out, "Did: remember notes.txt")
	save("one\ntwo again\n")
	s.send("/bg and go on\r")
	s.ends()
	r.waitAsked("and go on")
	users := r.model.requests("and go on")[0].users
	if len(users) != 2 || strings.Count(users[1], "notes.txt: changed line 2\n") != 1 || !strings.HasSuffix(users[1], "\n\nand go on") {
		t.Errorf("the model got %q", users)
	}
}
