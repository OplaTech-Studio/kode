package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// entriesOf is a conversation as another screen shows it: what the user wrote, what the model
// answered, and one step for each tool call. label names a call as the terminal does.
// broke has the calls of which it is known that they failed by themselves, whatever they say.
// known has the texts that were cleaned before, and takes the new ones; it may be nil.
func entriesOf(history []llm.Message, clean *eventScrubber, label func(name, args string) string, broke map[string]bool, known map[string]string) []fleet.Entry {
	results := map[string]llm.Message{}
	for _, m := range history {
		if m.Role == llm.RoleTool {
			results[m.ToolCallID] = m
		}
	}
	var out []fleet.Entry
	for i, m := range history {
		if i == 1 && strings.HasPrefix(history[0].Content, ui.CheckpointHeader) {
			continue // the answer to it is kode's, too
		}
		switch m.Role {
		case llm.RoleUser:
			out = append(out, userEntries(m, clean)...)
		case llm.RoleAssistant:
			text, cut := strings.CutSuffix(strings.TrimSpace(strings.ReplaceAll(m.Content, "\r\n", "\n")), agent.InterruptedNote)
			switch text = strings.TrimSpace(text); text {
			case "":
			case agent.DeclinedNote, agent.OldDeclinedNote: // which names a command that only a terminal has
				out = append(out, declinedHere)
			default:
				out = append(out, fleet.Entry{Kind: fleet.EntryText, Text: cleanedOnce(clean, known, text)})
			}
			if cut {
				out = append(out, stoppedHere)
			}
			for _, call := range m.ToolCalls {
				res := results[call.ID]
				out = append(out, doneEntry(label(call.Name, call.Arguments), clean, res.Content, res.IsError, broke[call.ID]))
			}
		}
	}
	return out
}

// cleanedOnce is text without secrets. That takes long, a second for what a night has brought, and a
// conversation is looked at after each step.
func cleanedOnce(clean *eventScrubber, known map[string]string, text string) string {
	out, ok := known[text]
	if !ok {
		out = clean.CleanModelText(text)
		if known != nil {
			known[text] = out
		}
	}
	return out
}

// stoppedHere stands where a turn was cut off, declinedHere where the user ended it with a no,
// and summarized where the conversation was
// compacted: for the model it begins there.
var (
	stoppedHere  = fleet.Entry{Kind: fleet.EntryNote, Text: "Stopped here."}
	declinedHere = fleet.Entry{Kind: fleet.EntryNote, Text: "Stopped, as you said no."}
	summarized   = fleet.Entry{Kind: fleet.EntryNote, Text: "What came before was summarized for the model."}
)

// maxKept bounds the entries from before a summary that a session goes on to show.
const maxKept = 20000

// afterSummary puts what a screen showed before a summary in front of now, which begins with
// one. The last messages are often left as they were, and stand behind it then.
func afterSummary(before, now []fleet.Entry) []fleet.Entry {
	same := min(len(before), len(now)-1)
	for same > 0 && !slices.Equal(before[len(before)-same:], now[1:1+same]) {
		same--
	}
	before = before[:len(before)-same]
	return slices.Concat(before[max(0, len(before)-maxKept):], now)
}

func userEntries(m llm.Message, clean *eventScrubber) []fleet.Entry {
	if strings.HasPrefix(m.Content, ui.CheckpointHeader) {
		return []fleet.Entry{summarized}
	}
	if ui.SaidByKode(m.Content) {
		return nil
	}
	var out []fleet.Entry
	runs, rest := ui.SplitBashContext(m.Content)
	for _, run := range runs {
		e := fleet.Entry{Kind: fleet.EntryStep, What: "You ran", How: oneLine(clean.Clean(run.Command)), Text: clean.Clean(lastPrinted(run.Stdout + "\n" + run.Stderr))}
		if run.ExitCode != 0 {
			e.State, e.Text = fleet.StepFailed, strings.TrimSpace(fmt.Sprintf("exit code %d\n%s", run.ExitCode, e.Text))
		}
		out = append(out, e)
	}
	if text := strings.TrimSpace(strings.ReplaceAll(ui.TypedText(rest), "\r\n", "\n")); text != "" || len(m.Images) > 0 {
		out = append(out, fleet.Entry{Kind: fleet.EntryMe, Text: clean.CleanModelText(text), Images: len(m.Images)})
	}
	return out
}

func stepEntry(label string, clean *eventScrubber, state string) fleet.Entry {
	what, how := ui.ToolDone(label)
	return fleet.Entry{Kind: fleet.EntryStep, What: what, How: clean.Clean(how), State: state}
}

// doneEntry is the step of a call that has the result content. In a saved conversation only its
// words say whether it was refused, unless broke knows that it was not.
func doneEntry(label string, clean *eventScrubber, content string, isError, broke bool) fleet.Entry {
	if !isError {
		e := stepEntry(label, clean, "")
		if e.What == "Ran" {
			e.Text = clean.Clean(lastPrinted(content))
		}
		return e
	}
	// Every tool writes a refusal like this, with the words that came with it.
	what, word, _ := strings.Cut(content, "; feedback: ")
	if broke || !strings.HasSuffix(what, "was not approved") || strings.Contains(what, "\n") {
		e := stepEntry(label, clean, fleet.StepFailed)
		e.Text = clean.Clean(failedWhy(label, content))
		return e
	}
	e := stepEntry(label, clean, fleet.StepRefused)
	word, _, _ = strings.Cut(word, anotherWay[:len("Reach the goal another way")]) // which some tools put on one line with it
	if e.Text = oneLine(clean.Clean(ui.FailureReason(word))); strings.TrimSpace(word) == ui.NobodyAnswered {
		e.Text = "Nobody answered in time."
	} else if !slices.ContainsFunc(refusesItself, func(begin string) bool { return strings.HasPrefix(word, begin) }) {
		e.State = fleet.StepDeclined
	}
	return e
}

// refusesItself has how a refusal begins that no person has given.
var refusesItself = []string{autoRefuses, nobodyDecides, "denied automatically", "only a person can "}

// printedRows is how many of the last lines that a command printed the other screens show.
const printedRows = 12

// lastPrinted is the end of what a command printed, without what kode adds to it for the model.
func lastPrinted(content string) string {
	lines := strings.Split(ui.TermSafe(stripANSI(content)), "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool {
		return strings.TrimSpace(l) == "" || strings.HasPrefix(l, "[kode: ") || strings.HasPrefix(l, "[output ")
	})
	before := ""
	if more := len(lines) - printedRows; more > 0 {
		before, lines = fmt.Sprintf("… %d %s before\n", more, textutil.Plural(more, "line", "lines")), lines[more:]
	}
	for i := range lines {
		if l := textutil.TruncateUTF8(lines[i], 300); l != lines[i] {
			lines[i] = l + "…"
		}
	}
	return before + strings.Join(lines, "\n")
}

// failedRows is how many of the last lines that a command printed say why it failed.
const failedRows = 3

// failedWhy is why the step with this label failed, for the user, out of what the model was told.
func failedWhy(label, content string) string {
	lines := strings.Split(strings.TrimSpace(ui.TermSafe(stripANSI(content))), "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" })
	if len(lines) == 0 {
		return ""
	}
	why := lines[0]
	if strings.HasPrefix(why, "exit code ") {
		if slices.ContainsFunc(lines, func(l string) bool {
			return strings.HasPrefix(l, "[") && strings.Contains(l, "sandbox") && strings.HasSuffix(l, "]")
		}) {
			why += tools.InTheWay
		}
		lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") }) // what kode adds for the model
		for _, l := range lines[max(1, len(lines)-failedRows):] {
			why += "\n" + ui.ClipOneLine(l, 200)
		}
		return why
	}
	// What a sub-agent wrote stands before why it did not finish.
	if at := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, " did not finish; check what it did ") }); at > 0 {
		why = strings.TrimPrefix(strings.Trim(lines[at-1], "[]"), "it failed: ")
	}
	if at := strings.LastIndex(why, ". "); at > 0 && strings.HasSuffix(why, ":") { // it leads to lines that are not shown
		why = why[:at+1]
	}
	tool, on, _ := strings.Cut(label, ": ")
	on, _, _ = strings.Cut(on, "  +") // the lines that an edit counts
	head := tool + " " + on + ": "
	if said := ui.FailureReason(why); strings.HasPrefix(why, head) && !strings.HasPrefix(said, head) {
		return oneLine(said) // there are words for it that name the file themselves
	}
	return oneLine(ui.FailureReason(ui.FormatError(strings.TrimPrefix(why, head))))
}

// sessionStatus is how a session stands, for a screen that watches it.
type sessionStatus struct {
	State   fleet.State `json:"state"`
	Waiting string      `json:"waiting,omitempty"`
	Summary string      `json:"summary"`
	Next    int64       `json:"next,omitempty"` // see nextTry
	Mode    string      `json:"mode"`
	Model   string      `json:"model,omitempty"`
	InTurn  bool        `json:"inTurn"`
	Since   int64       `json:"since,omitempty"` // when the turn began, in milliseconds
	Team    string      `json:"team,omitempty"`  // how its team stands, in a line
	Goal    *goalLine   `json:"goal,omitempty"`  // that it is at, also between two turns
	// Only says why the page cannot answer what the session asks now, and what to do.
	Only string `json:"only,omitempty"`
	// Agents are those who work beside a conversation without a team, and the latest who did.
	Agents []ui.PageAgent `json:"agents,omitempty"`
}

// goalLine is a goal at work as the rows above the input box of a terminal have it.
type goalLine struct {
	Goal string `json:"goal"`
	Turn string `json:"turn"` // such as "turn 2"
	Now  string `json:"now"`  // what happens, as the check of kode runs between two turns
}

// liveTalk keeps the feed of a session: the conversation as it is saved, and behind it what the
// step under way has brought so far. The methods do nothing on nil.
type liveTalk struct {
	feed  *fleet.Feed
	clean *eventScrubber
	label func(name, args string) string
	lets  func(args string) int // see letsRun

	mu      sync.Mutex
	base    []fleet.Entry
	summary string          // that the conversation begins with now
	model   string          // that answers
	kept    []fleet.Entry   // from before it
	text    strings.Builder // that the model has written in this step
	calls   []liveCall
	broke   map[string]bool   // the calls that failed and that nobody refused
	known   map[string]string // the texts of base as they were and without secrets
	notes   []talkNote        // what no message of the model holds, by their places
	fail    string
	due     bool // tell runs soon

	write   func(name string, content []byte) // into the directory of the session, nil without one
	written string                            // of notesFile, what it holds
}

// tellEvery is how often what the model writes is passed on.
const tellEvery = 40 * time.Millisecond

// talkNote stands before the entry At, as no part of the saved conversation.
type talkNote struct {
	At    int         `json:"at"`
	Entry fleet.Entry `json:"entry"`
	waits bool        // for the message that it stands below
	Sum   string      `json:"sum,omitempty"` // of the files that it is about
}

const (
	// notesFile has the notes in the directory of a session, for its next process and for who looks
	// while it has none: how a goal ended in the night is read in the morning.
	notesFile     = "notes.json"
	maxKeptNotes  = 200
	maxNotesBytes = 512 << 10
)

// keptNotes reads the notes of the session with this directory.
func keptNotes(dir string) (notes []talkNote) {
	raw, err := config.ReadRegularFileMax(filepath.Join(dir, notesFile), maxTeamFile)
	if err != nil || json.Unmarshal(raw, &notes) != nil {
		return nil
	}
	return notes
}

// withNotes puts the notes, which are in the order of their places, among the entries. That a turn
// stopped is not said once more beside why it did.
func withNotes(all []fleet.Entry, notes []talkNote) []fleet.Entry {
	out, done := make([]fleet.Entry, 0, len(all)+len(notes)), 0
	for _, n := range notes {
		at := max(done, min(n.At, len(all)))
		out = append(append(out, all[done:at]...), n.Entry)
		done = at
	}
	out = append(out, all[done:]...)
	kept := out[:0]
	for i, e := range out {
		if e == stoppedHere && (i+1 < len(out) && out[i+1].What == notePaused || len(kept) > 0 && kept[len(kept)-1].What == notePaused) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// remember takes up the notes of the process before, and has write keep them from now on. first is
// that there is nothing in the conversation yet.
func (l *liveTalk) remember(dir string, write func(name string, content []byte)) (first bool) {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.write != nil {
		return false
	}
	l.write = write
	before := slices.DeleteFunc(keptNotes(dir), func(n talkNote) bool { return n.At < 0 || n.At > len(l.base) })
	l.notes = append(before, l.notes...)
	l.tell()
	l.feed.Begin()
	return len(l.base)+len(l.notes) == 0
}

// note adds an entry that is no part of what the model gets. l.mu is held.
func (l *liveTalk) note(at int, e fleet.Entry) {
	l.notes = append(l.notes, talkNote{At: at, Entry: e})
	l.keepNotes()
	l.tell()
}

// keepNotes writes the last notes down, by their places in the conversation as it is saved: what
// was before a summary is in this process alone. l.mu is held.
func (l *liveTalk) keepNotes() {
	if l.write == nil {
		return
	}
	kept, room := []talkNote{}, maxNotesBytes
	for _, n := range slices.Backward(l.notes) {
		n.At -= len(l.kept)
		if room -= len(n.Entry.Text); n.At < 0 || room < 0 || len(kept) == maxKeptNotes {
			break
		}
		kept = append(kept, n)
	}
	slices.Reverse(kept)
	if raw, err := json.Marshal(kept); err == nil && string(raw) != l.written {
		l.written = string(raw)
		l.write(notesFile, raw)
	}
}

type liveCall struct {
	id    string
	entry fleet.Entry
}

// saved takes the conversation as it is, in the place of what came piece by piece.
func (l *liveTalk) saved(history []llm.Message) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.known == nil || len(l.known) > 2*len(history) { // of what was taken back or summarized
		l.known = map[string]string{}
	}
	base, summary := entriesOf(history, l.clean, l.label, l.broke, l.known), ""
	if len(base) > 0 && base[0] == summarized {
		summary = history[0].Content
	}
	if summary != l.summary {
		if l.kept = nil; summary != "" {
			all := afterSummary(l.base, base)
			l.kept = all[:len(all)-len(base)]
		}
		if summary == "" || len(l.kept) == maxKept { // another conversation, or a part of it is gone
			l.notes = nil
		}
		for i := range l.notes { // the word of the summary stands before what was left as it was
			if l.notes[i].At > len(l.kept) {
				l.notes[i].At++
			}
		}
		l.summary = summary
	}
	if before := len(l.base); len(l.kept)+len(base) < before { // a part was taken back
		l.notes = slices.DeleteFunc(l.notes, func(n talkNote) bool { return n.At > len(l.kept)+len(base) || len(base) == 0 })
	}
	l.base = slices.Concat(l.kept, base)
	for i := range l.notes {
		l.notes[i].waits = l.notes[i].waits && l.notes[i].At > len(l.base)
	}
	l.text.Reset()
	l.calls = nil
	l.keepNotes()
	l.tell()
}

// answered notes what the user has said on the page to the step that runs.
func (l *liveTalk) answered(text string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.note(l.here(), fleet.Entry{Kind: fleet.EntryNote, Text: text, State: fleet.NoteYes})
}

// here is the place of what happens now: below what has come, and above the steps that still run.
// l.mu is held.
func (l *liveTalk) here() int {
	at := len(l.base) + len(l.calls)
	if strings.TrimSpace(l.text.String()) != "" {
		at++
	}
	for i := len(l.calls) - 1; i >= 0 && slices.Contains([]string{fleet.StepRuns, fleet.StepChecked}, l.calls[i].entry.State); i-- {
		at--
	}
	return at
}

// shows puts what a command says into the conversation of the other screens. It is no part of
// what the model gets.
func (l *liveTalk) shows(command, text string, markdown bool) {
	if l == nil || strings.TrimSpace(text) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := fleet.Entry{Kind: fleet.EntryShown, What: command, Text: l.clean.Clean(stripANSI(text))}
	if markdown {
		e.State = fleet.ShownMarkdown
	}
	l.note(len(l.base), e)
}

// under puts what a command says below the message that it is about to send to the model.
func (l *liveTalk) under(text string) {
	if l == nil || strings.TrimSpace(text) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notes = append(l.notes, talkNote{At: len(l.base) + 1, Entry: fleet.Entry{Kind: fleet.EntryNote, Text: l.clean.Clean(stripANSI(text))}, waits: true})
}

// says puts a line of kode that matters to somebody who is away into the conversation of the other
// screens. state is NoteYes or NoteNo for how something ended.
func (l *liveTalk) says(text, state string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	text = l.clean.Clean(stripANSI(text))
	if state == notePaused {
		l.paused(text)
		return
	}
	l.note(l.here(), fleet.Entry{Kind: fleet.EntryNote, Text: text, State: state})
}

// notePaused marks the note of why a turn broke off that goes on by itself, in place of a state.
const notePaused = "paused"

// paused says why a turn broke off. A night of tries that fail in the same way is one pause. l.mu is
// held.
func (l *liveTalk) paused(why string) {
	if n := len(l.notes); n > 0 && l.notes[n-1].Entry.What == notePaused && strings.HasSuffix(l.notes[n-1].Entry.Text, ": "+why) {
		since := l.base[min(l.notes[n-1].At, len(l.base)):]
		if !slices.ContainsFunc(since, func(e fleet.Entry) bool { return e != stoppedHere }) {
			return
		}
	}
	l.note(l.here(), fleet.Entry{Kind: fleet.EntryNote, What: notePaused, Text: "Paused at " + time.Now().Format("15:04") + ": " + why})
}

// waitsWith marks the note of what the work beside the conversation waits for the user with.
const waitsWith = "waits"

// stuck says once what that is, "" that it waits no more. Their answer and what came of it stand below
// it then, and not above, and it is no alarm any longer.
func (l *liveTalk) stuck(why string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	said, over := false, false
	for i := range l.notes {
		if e := &l.notes[i].Entry; e.What == waitsWith && e.State == fleet.NoteNo {
			if e.Text == why {
				said = true
			} else {
				e.State, over = "", true
			}
		}
	}
	switch {
	case why != "" && !said:
		l.note(l.here(), fleet.Entry{Kind: fleet.EntryNote, What: waitsWith, Text: why, State: fleet.NoteNo})
	case over:
		l.keepNotes()
		l.tell()
	}
}

// aims says below the message that began a goal what kode goes on until. A goal that has come here from
// another process has said so in a terminal only. check is its command, "" without one.
func (l *liveTalk) aims(check string) {
	if l == nil {
		return
	}
	text := "kode goes on until the model has shown that it holds"
	if check != "" {
		text = "kode goes on until this passes: " + l.clean.Clean(ui.TermSafe(check))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if slices.ContainsFunc(l.notes, func(n talkNote) bool { return strings.HasPrefix(n.Entry.Text, text) }) {
		return
	}
	at := len(l.base)
	for i, e := range slices.Backward(l.base) {
		if e.Kind == fleet.EntryMe && strings.HasPrefix(e.Text, "/goal ") {
			at = i + 1
			break
		}
	}
	i := slices.IndexFunc(l.notes, func(n talkNote) bool { return n.At >= at }) // they are in the order of their places
	if i < 0 {
		i = len(l.notes)
	}
	l.notes = slices.Insert(l.notes, i, talkNote{At: at, Entry: fleet.Entry{Kind: fleet.EntryNote, Text: text + " · /goal stop ends it"}})
	l.keepNotes()
	l.tell()
}

// modelIs marks the note of which model goes on.
const modelIs = "model"

// answers says that another model goes on with the conversation than before, by whatever way the user
// has chosen it. One that is changed again before anything happens is said once.
func (l *liveTalk) answers(model string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	was := l.model
	if l.model = model; was == "" || was == model || len(l.base) == 0 {
		return
	}
	at := l.here()
	l.notes = slices.DeleteFunc(l.notes, func(n talkNote) bool { return n.Entry.What == modelIs && n.At == at })
	l.note(at, fleet.Entry{Kind: fleet.EntryNote, What: modelIs, Text: l.clean.Clean(termSafe(model)) + " goes on from here"})
}

// changed says where the changes of the session are, in the place of what it has said of them before, and
// reports whether that is news. The same words about the same files, for which sum stands, stay where
// they were said: a line that stands below every answer is soon read no more.
func (l *liveTalk) changed(where, sum string) (news bool) {
	if l == nil || where == "" {
		return true
	}
	where = l.clean.Clean(stripANSI(where))
	l.mu.Lock()
	defer l.mu.Unlock()
	if slices.ContainsFunc(l.notes, func(n talkNote) bool { return n.Entry.What == changesAre && n.Entry.Text == where && n.Sum == sum }) {
		return false
	}
	l.notes = slices.DeleteFunc(l.notes, func(n talkNote) bool { return n.Entry.What == changesAre })
	l.notes = append(l.notes, talkNote{At: len(l.base), Entry: fleet.Entry{Kind: fleet.EntryNote, What: changesAre, Text: where}, Sum: sum})
	l.keepNotes()
	l.tell()
	return true
}

// placeOnPage says where the changes of the session are to somebody who has no terminal there, and how
// they come into the folder of the user. It is "" without any, or when they are in that folder.
func (b *bgSession) placeOnPage(ctx context.Context) string {
	if b == nil || b.wt.dir == "" {
		return ""
	}
	_, open, commits, err := b.repl.app.changesIn(ctx, b.wt)
	if err != nil || open+commits == 0 {
		return ""
	}
	var made []string
	if commits > 0 {
		made = append(made, fmt.Sprintf("%d %s", commits, textutil.Plural(commits, "commit", "commits")))
	}
	if names, _, err := b.repl.app.openNamesIn(ctx, b.wt); err == nil && len(names) > 0 {
		made = append(made, firstNames(names)+" changed")
	}
	return fmt.Sprintf("%s, in the copy only. To apply %s, type /worktrees in kode on the computer.", strings.Join(made, ", and "), textutil.Plural(open+commits, "it", "them"))
}

// changesAre marks the note of where the changes are, of which there is one.
const changesAre = "changes"

// failed says why the turn broke off, "" that it has not.
func (l *liveTalk) failed(why string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = why
	l.tell()
}

// tell brings the feed up to date. l.mu is held.
func (l *liveTalk) tell() {
	all := l.base[:len(l.base):len(l.base)]
	if text := strings.TrimSpace(l.text.String()); text != "" {
		all = append(all, fleet.Entry{Kind: fleet.EntryText, Text: l.clean.CleanModelText(text)})
	}
	for _, c := range l.calls {
		all = append(all, c.entry)
	}
	if l.fail != "" {
		if n := len(all); n > 0 && all[n-1] == stoppedHere {
			all = all[: n-1 : n-1] // the reason says it too
		}
		all = append(all, fleet.Entry{Kind: fleet.EntryFail, Text: l.fail})
	}
	l.feed.Sync(withNotes(all, slices.DeleteFunc(slices.Clone(l.notes), func(n talkNote) bool { return n.waits && l.fail == "" })))
}

// mainAgent is the name in the events of the agent that the user talks to.
const mainAgent = "main"

// watch has the hooks of a turn tell the feed what happens. history is the conversation so far.
func (l *liveTalk) watch(hooks *agent.TurnHooks, history func() []llm.Message) {
	if l == nil {
		return
	}
	step, delta, start, done := hooks.OnStepStart, hooks.OnStreamDelta, hooks.OnToolStart, hooks.OnToolDone
	hooks.OnStepStart = func(n int) {
		l.saved(history()) // with what the user sent into the turn, and without a cut answer
		if step != nil {
			step(n)
		}
	}
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if ev.TextDelta != "" {
			l.wrote(ev.TextDelta)
		}
		return delta(ev)
	}
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		l.call(ev, stepEntry(l.label(ev.ToolName, ev.Arguments), l.clean, fleet.StepRuns))
		start(ev)
	}
	hooks.OnToolDone = func(ev agent.ToolEvent, res agent.ToolResult) {
		broke := res.IsError && !res.UserRejected
		if ev.AgentName == mainAgent {
			l.mu.Lock()
			if l.broke == nil {
				l.broke = map[string]bool{}
			}
			l.broke[ev.CallID] = broke
			l.mu.Unlock()
		}
		e := doneEntry(l.label(ev.ToolName, ev.Arguments), l.clean, res.Content, res.IsError || res.UserRejected, broke)
		l.call(ev, e)
		if e.State == fleet.StepRefused && ev.AgentName == mainAgent && ev.ToolName == "bash" && l.lets != nil {
			l.offers(l.lets(ev.Arguments))
		}
		if done != nil {
			done(ev, res)
		}
	}
}

// mayAfterAll marks the note of a command that was refused and that the user can let run. Its text ends
// with the command of kode that does.
const mayAfterAll = "allow"

// offers says that the command which was refused last can run as number n of /recap, 0 that it cannot.
func (l *liveTalk) offers(n int) {
	if n == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.note(l.here(), fleet.Entry{Kind: fleet.EntryNote, What: mayAfterAll, Text: fmt.Sprintf("You can read it and let it run after all: /recap allow %d", n)})
}

// letsRun is the number under which /recap allow lets the command of a call run that has just been
// refused, 0 when it does not.
func (b *bgSession) letsRun(args string) int {
	var call struct{ Command string }
	all := slices.DeleteFunc(b.repl.app.diary.read(b.repl.active.currentID()), func(h happened) bool { return h.Kind != diaryRefused || h.Asked == nil })
	if json.Unmarshal([]byte(args), &call) != nil || len(all) == 0 || all[len(all)-1].Asked.Action != call.Command {
		return 0
	}
	return 1 + slices.IndexFunc(eachOnce(all), func(r refusal) bool { return r.same(all[len(all)-1]) })
}

// wrote takes a piece of the answer. All of it is cleaned each time it is passed on, as a secret
// may come in two pieces, so that is not done for each of them.
func (l *liveTalk) wrote(piece string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text.WriteString(piece)
	if l.due {
		return
	}
	l.due = true
	time.AfterFunc(tellEvery, func() {
		defer crash.Recover()
		l.mu.Lock()
		defer l.mu.Unlock()
		l.due = false
		l.tell()
	})
}

// call notes a tool call of the main agent; those of sub-agents are theirs.
func (l *liveTalk) call(ev agent.ToolEvent, entry fleet.Entry) {
	if ev.AgentName != mainAgent {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.calls {
		if l.calls[i].id == ev.CallID {
			l.calls[i].entry = entry
			l.tell()
			return
		}
	}
	l.calls = append(l.calls, liveCall{id: ev.CallID, entry: entry})
	l.tell()
}

// wouldDo is what a step would do that ui.ToolDone calls so once it is done.
var wouldDo = map[string]string{"Ran": "run", "Read": "read", "Fetched": "open", "Edited": "edit", "Wrote": "write", "Deleted": "delete", "Moved": "move", "Typed": "type into"}

type judgeFunc = func(ctx context.Context, req ui.Request) (ui.ApprovalResult, bool)

// checks has the other screens say of the step of the main agent that ctx runs for that it is checked,
// and not that it runs, until over: in auto mode the second model thinks about it, and that takes
// minutes when its provider refuses.
func (b *bgSession) checks(ctx context.Context) (over func()) {
	ev, ok := agent.ToolEventFromContext(ctx)
	if b == nil || !ok || ev.AgentName != mainAgent || !b.repl.app.Authorizer.Unattended() {
		return func() { /* nothing was said */ }
	}
	runs := stepEntry(b.talk.label(ev.ToolName, ev.Arguments), b.clean, fleet.StepRuns)
	checked := runs
	checked.State, checked.What = fleet.StepChecked, "Checking whether it may "+cmp.Or(wouldDo[runs.What], "use "+runs.What)
	b.talk.call(ev, checked)
	b.working(fleet.Working, checked.What+" "+checked.How)
	return func() {
		b.talk.call(ev, runs)
		b.working(fleet.Working, ui.ToolSummary(cmp.Or(ev.Summary, ev.ToolName)))
	}
}

// standsStill is for a wait for the second model, which can take the night: the call of ctx is checked
// until it has said something, and others may work meanwhile. over looks whether the user has written:
// the turn reads that only with its next step, but they can be asked now.
func (b *bgSession) standsStill(ctx context.Context) (over func()) {
	if b == nil {
		return func() { /* who is here is seen by their keys */ }
	}
	b.checks(ctx)
	b.giveSlot()
	return func() {
		waiting, err := b.store.Pending(ctx, b.id)
		b.mu.Lock()
		news := err == nil && len(waiting) > b.unread
		b.mu.Unlock()
		if news {
			b.somebodyIsThere(len(waiting))
		}
	}
}

// hear answers what need not wait, and shows here what does.
func (b *bgSession) hear() {
	defer crash.Recover()
	b.answerNow()
	b.showWaiting()
}

// showWaiting has the terminal show what has come from other screens and is not read yet.
func (b *bgSession) showWaiting() {
	b.showing.Lock() // or what was looked up before the turn took it would be shown after that
	defer b.showing.Unlock()
	b.mu.Lock()
	r := b.repl
	b.mu.Unlock()
	if r == nil || r.editor == nil {
		return
	}
	if waiting, err := b.store.Pending(b.ctx, b.id); err == nil {
		r.editor.ShowElsewhere(waiting)
	}
}

// somebodyIsThere is for what the user has sent, of which unread is left: who writes from another
// device is asked again, as who touches a key is.
func (b *bgSession) somebodyIsThere(unread int) {
	b.mu.Lock()
	b.unread = unread
	b.mu.Unlock()
	if b.repl.editor != nil {
		b.repl.editor.SomebodyIsThere()
	}
}

// whileJudged is judge with a word of it on the other screens, see checks. What it leaves to the user
// is theirs to say.
func (b *bgSession) whileJudged(judge judgeFunc) judgeFunc {
	return func(ctx context.Context, req ui.Request) (ui.ApprovalResult, bool) {
		over := b.checks(ctx)
		res, ok := judge(ctx, req)
		if !ok || res.Approved {
			over()
		}
		return res, ok
	}
}

// worthATime is how long a try has to be away to be announced with its time.
const worthATime = 5 * time.Second

// asksAgainAt reads that time.
var asksAgainAt = regexp.MustCompile(`^asks again at (\d\d:\d\d:\d\d): `)

// nextTry is when the model is asked again, in milliseconds, of a session that says summary of itself;
// 0 when it does not say that. now is a moment near it.
func nextTry(summary string, now time.Time) int64 {
	said := asksAgainAt.FindStringSubmatch(summary)
	if said == nil {
		return 0
	}
	at, err := time.ParseInLocation(time.DateTime, now.Format(time.DateOnly)+" "+said[1], now.Location())
	if err != nil {
		return 0
	}
	switch half := 12 * time.Hour; { // midnight is between the two
	case at.Before(now.Add(-half)):
		at = at.AddDate(0, 0, 1)
	case at.After(now.Add(half)):
		at = at.AddDate(0, 0, -1)
	}
	return at.UnixMilli()
}

// refusedFor is asksAgain with the reason in words.
func (b *bgSession) refusedFor(why string, delay time.Duration) {
	if b == nil {
		return
	}
	again := "asks again"    // in front, as a list cuts the end of a line
	if delay >= worthATime { // another number for each second would only flicker
		again += " at " + time.Now().Add(delay).Format(time.TimeOnly)
	}
	b.works(fleet.Working, fleet.WaitProvider, again+": "+why)
}

// showStatus tells the feed how the session stands. b.mu is not held.
func (b *bgSession) showStatus(r fleet.Report) {
	if b.host == nil || b.repl == nil {
		return
	}
	if first := b.talk.remember(b.store.Dir(b.id), b.keepFile); first && b.wt.dir != "" {
		b.talk.says("kode works in a copy of "+b.home()+". Nothing changes in the folder itself until you apply it.", "")
	}
	b.mu.Lock()
	switch {
	case !r.InTurn:
		b.turnBegan = time.Time{}
	case b.turnBegan.IsZero():
		b.turnBegan = time.Now()
	}
	st := sessionStatus{State: r.State, Waiting: r.Waiting, Summary: r.Summary, InTurn: r.InTurn, Mode: string(b.repl.app.Authorizer.Mode()), Model: b.repl.app.LLMRouter.ModelsSnapshot().Main.Model}
	st.Next = nextTry(r.Summary, time.Now())
	if !b.turnBegan.IsZero() {
		st.Since = b.turnBegan.UnixMilli()
	}
	st.Team, st.Agents = b.team.line, b.team.agents
	b.mu.Unlock()
	if r.Waiting == fleet.WaitBlocked { // the page shows who works beside it
		r.Waiting, st.Waiting = fleet.WaitLimit, fleet.WaitLimit
	}
	b.talk.answers(b.repl.app.LLMRouter.Chosen().Model) // one that stands in for it has a line of its own
	if why := b.line(b.repl.app.stuckOn()); why == "" || r.Waiting == fleet.WaitLimit && r.Summary == why {
		b.talk.stuck(why)
	}
	if goal := b.repl.app.goalState.Load(); goal != nil && goal.Ended.IsZero() {
		st.Goal = &goalLine{Goal: b.line(oneLine(goal.Goal)), Turn: ui.TurnOf(goal.Turn, goal.Most), Now: b.line(oneLine(goal.Now))}
	}
	b.host.Feed.SetStatus(st)
}

// goalMoved shows how the goal stands now. It may be called while telling is held, as by a session
// that has just moved here, so it waits for that elsewhere.
func (b *bgSession) goalMoved() {
	if b == nil {
		return
	}
	go func() {
		defer crash.Recover()
		b.teamsChanged("") // a check may take half an hour, and the list says what goes on, too
		b.telling.Lock()
		defer b.telling.Unlock()
		b.mu.Lock()
		now := b.now
		b.mu.Unlock()
		b.showStatus(now)
	}()
}

// says is liveTalk.says for a session that may have no other screens.
func (b *bgSession) says(text, state string) {
	if b != nil {
		b.talk.says(text, state)
	}
}

// wentWell is the state of a note of how something ended.
func wentWell(ok bool) string {
	if ok {
		return fleet.NoteYes
	}
	return fleet.NoteNo
}

// tells shows a line in the terminal, and says it to who watches the session elsewhere.
func (a *app) tells(text, state string) {
	if a.activity != nil {
		a.activity.Info(text)
	}
	a.background.says(text, state)
}

// showTurnEnd shows the conversation as the turn has left it.
func (b *bgSession) showTurnEnd(err error) {
	why := ""
	if err != nil && !endsQuietly(err) {
		why = b.line(ui.FormatError(err.Error()))
	}
	history := b.repl.session.History()
	b.talk.saved(history)
	b.talk.failed(why)
	b.mu.Lock()
	out := b.outcome
	b.mu.Unlock()
	// The status says why a turn ended early, but only as long as nothing else happens. The model
	// may have it as its last message.
	if err == nil && !out.StoppedByUser && out.Notice != "" && (len(history) == 0 || !strings.Contains(history[len(history)-1].Content, out.Notice)) {
		b.talk.says(strings.Trim(out.Notice, "[]"), fleet.NoteNo)
	}
}

// endsQuietly reports whether the user themselves ended the turn.
func endsQuietly(err error) bool {
	return errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled)
}
