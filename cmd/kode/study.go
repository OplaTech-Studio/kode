package main

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// study is /study: the model teaches the user a topic until they can do it alone. All that it asks
// of the model is in one message, so it costs nothing in a conversation without it. What the user
// can do, and what showed it, is the task list and a file in their folder.
type study struct {
	app     *app
	session func() string // the conversation that is open
	history func() []llm.Message

	mu    sync.Mutex
	of    string    // the conversation that topic was looked up for
	topic string    // "" while nothing is studied
	began time.Time // the last turn
	over  bool      // it has ended, and the model does not know that yet
}

// study is the one of the session, nil before its prompt is there. The line below the input box
// asks for it, which may be on the screen before that.
func (a *app) study() *study { return a.studyRef.Load() }

const (
	studyUsage = "usage: /study <topic> · /study stop"
	studyFiles = "study" // the folder of its files, in that of the user
	// studyHolds ends what the model is told, so that a message which has it has all of it.
	studyHolds = "This holds for all that we write from here on, until I end it."
)

// command is /study.
func (s *study) command(ctx context.Context, args string) (slash.Result, error) {
	topic := s.now()
	switch {
	case args == "" && topic == "":
		return slash.Result{Output: "kode teaches you a topic step by step, until you can do it alone; nothing is studied now\n" + studyUsage}, nil
	case args == "":
		return slash.Result{Output: "study: " + ui.TermSafe(topic) + "; what you can do already is in the task list\n/study stop ends it"}, nil
	case strings.EqualFold(args, "stop") && topic == "":
		return slash.Result{}, errors.New("nothing is studied now; " + studyUsage)
	case strings.EqualFold(args, "stop"):
		return s.stop(topic), nil
	case s.app.loopStatus.Load() != nil:
		return slash.Result{}, errors.New("a goal or a loop is at work; end it with /goal stop or /loop stop first")
	}
	first, says := s.beginning(args), ""
	if topic != "" && studyFile(topic) != studyFile(args) && !s.written(topic) {
		first = "We leave " + textutil.OneLine(topic, 80) + ": write down in " + studyFile(topic) + " how far I am with it, as agreed, before anything else. Then: " + first
		says = ui.TermSafe(topic) + " ends here, and " + studyFile(topic) + " keeps how far you are\n"
	}
	if err := s.keep(args); err != nil {
		return slash.Result{}, err
	}
	return slash.Result{
		Output:      says + "it goes on until you end it: /study stop. A question about something else is answered as always",
		AgentPrompt: s.opening(args, first),
	}, nil
}

// written reports whether the model has written down how far the user is with topic in this turn.
func (s *study) written(topic string) bool {
	s.mu.Lock()
	began := s.began
	s.mu.Unlock()
	info, err := os.Stat(s.place(studyFile(topic)))
	return err == nil && !began.IsZero() && info.ModTime().After(began)
}

// stop ends it, and has the model write down how far the user is unless it has just done so.
func (s *study) stop(topic string) slash.Result {
	file, written := studyFile(topic), s.written(topic)
	s.forget()
	s.app.clearTodos() // it was the list of what they learned; the conversation has it for the file
	if written {
		s.mu.Lock()
		s.over = true
		s.mu.Unlock()
		return slash.Result{Output: "study is over; " + file + " says how far you are, and the next /study of it begins there"}
	}
	return slash.Result{
		Output:      "study is over",
		AgentPrompt: "Let us stop studying here. Write down in " + file + " how far I am, as agreed, and end with one sentence. From now on answer as always. " + ui.MyLanguage,
	}
}

func (s *study) forget() {
	_ = os.Remove(s.path(s.session()))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.topic = ""
}

// goesAlong has what was studied in the conversation from go on in the copy of it that is open now.
func (s *study) goesAlong(from string) {
	if s == nil {
		return
	}
	if topic, err := config.ReadRegularFile(s.path(from)); err == nil {
		_ = s.keep(strings.TrimSpace(string(topic))) // without it the user begins again with /study
	}
}

// wentBack ends it when the user has gone back to before it began.
func (s *study) wentBack() {
	if s != nil && s.now() != "" && !slices.ContainsFunc(s.history(), func(m llm.Message) bool { return strings.Contains(m.Content, ui.StudyOpening) }) {
		s.forget()
	}
}

// before has the model read again how studying goes when a summary has taken the place of what it
// was told, and notes when a turn began.
func (s *study) before(prompt string) string {
	topic := s.now()
	s.mu.Lock()
	over := s.over
	s.over, s.began = false, time.Now()
	s.mu.Unlock()
	if topic == "" {
		if over && prompt != "" {
			return ui.ContextBlock("study", "The user has ended /study: answer as always from here on.") + "\n\n" + prompt
		}
		return prompt
	}
	// A summary may keep a message of the user without its middle.
	told := func(text string) bool {
		return strings.Contains(text, goalOf(topic)) && strings.Contains(text, studyRules) && strings.Contains(text, studyHolds)
	}
	if prompt == "" || told(prompt) || slices.ContainsFunc(s.history(), func(m llm.Message) bool { return m.Role == llm.RoleUser && told(m.Content) }) {
		return prompt
	}
	return ui.ContextBlock("study", s.opening(topic, "We are in the middle of this: go on where the task list says, and begin nothing anew.")) + "\n\n" + prompt
}

// now is the topic of the conversation that is open, "" without one.
func (s *study) now() string {
	if s == nil {
		return ""
	}
	id := s.session()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.of != id {
		raw, _ := config.ReadRegularFile(s.path(id)) // without the file nothing is studied
		s.of, s.topic, s.began, s.over = id, strings.TrimSpace(string(raw)), time.Time{}, false
	}
	return s.topic
}

// keep notes the topic for the conversation, also for when it is opened again.
func (s *study) keep(topic string) error {
	id := s.session()
	if err := config.AtomicWriteFile(s.path(id), []byte(topic), 0o600); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.of, s.topic, s.over = id, topic, false
	return nil
}

func (s *study) path(sessionID string) string {
	return filepath.Join(s.app.Workspace.ProjectStateDir, "study-"+filepath.Base(cmp.Or(sessionID, "none")))
}

// footer says that something is studied, and how that ends.
func (s *study) footer() string {
	topic := s.now()
	if topic == "" {
		return ""
	}
	return "study: " + ui.ClipOneLine(topic, 30) + " (/study stop)"
}

// place is where the model finds file, which it names from the root of the project.
func (s *study) place(file string) string {
	return filepath.Join(s.app.Workspace.WorktreeRoot, filepath.FromSlash(file))
}

// studyFile is where it is written how far the user is with topic. The model may name the file of
// last time as the topic.
func studyFile(topic string) string {
	topic = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(topic), studyFiles+"/"), ".md")
	words := strings.FieldsFunc(strings.ToLower(topic), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) && !unicode.IsMark(c) })
	return path.Join(studyFiles, cmp.Or(strings.Trim(textutil.TruncateUTF8(strings.Join(words, "-"), 60), "-"), "notes")+".md")
}

func goalOf(topic string) string { return "<goal>\n" + textutil.EscapeTag(topic, "goal") + "\n</goal>" }

// beginning says how the model finds out where the user stands.
func (s *study) beginning(topic string) string {
	file := studyFile(topic)
	if _, err := os.Stat(s.place(file)); !errors.Is(err, fs.ErrNotExist) {
		return "Read " + file + " from last time: what it says now is right, I may have corrected it. Begin with two short questions about what is shaky there, with other numbers than then, and go on from there."
	}
	return "Look into " + studyFiles + "/ whether there is a file about this under another name. If not, find out where I stand, in at most two questions at once."
}

// opening is what the model is told of topic, first how it begins or goes on.
func (s *study) opening(topic, first string) string {
	return ui.StudyOpening + "\n\n" + goalOf(topic) + "\n\nHow it goes:\n- " + first + studyRules +
		"\n- When I want to stop, write " + studyFile(topic) + ": what I can do alone and what showed it, what is shaky, and the next step, in plain words that I can read and correct by hand. Then give /study stop with kode_info.\n" +
		ui.MyLanguage + " " + studyHolds
}

// studyRules are the same for every topic.
const studyRules = `
- Part the topic into five to eight small things that one can do, not know, and put them on the task list, each in a few plain words with its state and what showed it: pending is not yet or shaky, in_progress what we are on, completed can do it or sits. That you have explained it changes nothing.
  not yet: I have not done it.
  shaky: done with a hint, or wrong after it was right.
  can do it: done alone without a hint; write down what showed it: the cell that you ran and its result, the number that I computed, what I predicted before the run and why.
  sits: can do it on an earlier day, by the file, and again today with other numbers. So nothing sits on the first day.
  Where it can be run, the run decides and not you; where only you can judge, say so there. Change one thing at a time, in the moment that it was shown.
- One idea at a time, in at most eight lines: first a picture or a small example with numbers, then the name and the formula. End with one task that I can get wrong, with other numbers than yours and without its answer, and wait.
- I do it alone: predict a result, compute by hand, or write the few lines that matter, in my notebook if I have one. Read and run it yourself, never ask me to paste, and write nothing into it unless I ask.
- Stuck: a hint, then a smaller step. When I ask for the solution, give it at once; it shows nothing of me, the same with other numbers does.
- When I am wrong, also when I insist, do not tell me the answer: give me a case that I can count or run. When I am right, say so, and no more praise than that.
- "I see" after you have explained shows nothing: have me do it. When I say that I knew something before, mark it completed with "said by me" and go on without arguing. A mark that I take away is gone.
- When I am tired or it is too much: one picture or one sentence, no task and no question about the topic.
- A question about something else you answer as always, without a lesson around it.`
