package main

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What happened is the kind of an entry of the diary.
const (
	diaryTyped   = "typed"   // the user wrote something
	diaryTurn    = "turn"    // a turn is over
	diaryRefused = "refused" // something was not allowed
	diaryFile    = "file"    // a file was changed
	diaryBack    = "back"    // /rewind put a file back; the lines are what is left of all changes to it
	diaryCommit  = "commit"
	diaryAgent   = "agent"   // a sub-agent is done
	diaryCommand = "command" // a command in the background is done
	diaryLet     = "let"     // the user let a refused command run
	diaryRan     = "ran"     // a refused command ran later, as it was asked again and allowed
	diaryGoal    = "goal"    // a goal is over
	diaryWait    = "wait"    // a provider was waited for
)

// happened is an entry of the diary.
type happened struct {
	At   int64  `json:"at"` // in milliseconds
	Kind string `json:"kind"`
	What string `json:"what,omitempty"`
	Why  string `json:"why,omitempty"`
	By   string `json:"by,omitempty"` // who refused it, or which agent did it
	Bad  bool   `json:"bad,omitempty"`
	// More is of a turn that was cut to move the session: the rest of it has an entry of its own. It is
	// also of a wait that is not over.
	More bool `json:"more,omitempty"`
	// Took is the milliseconds of a turn or a wait, without those in which the user was asked, and the
	// others are what a turn used.
	Took   int64   `json:"took,omitempty"`
	Cost   float64 `json:"cost,omitempty"`
	In     int     `json:"in,omitempty"`
	Cached int     `json:"cached,omitempty"`
	Out    int     `json:"out,omitempty"`
	// Asked is the question about a command that the second model refused, where the user can let it run
	// after all: see app.refused. Sum is where it would have run and what, or what an edit made of a file.
	Asked *ui.Request `json:"asked,omitempty"`
	Sum   string      `json:"sum,omitempty"`
	// Until is when a wait was to be over that began with this entry.
	Until int64 `json:"until,omitempty"`
	// Added and Removed are the lines of a file.
	Added   int `json:"added,omitempty"`
	Removed int `json:"removed,omitempty"`
}

const (
	diaryDir = "recaps"
	// diaryMost is how large the file of a session gets before its older half goes.
	diaryMost = 1 << 20
	diaryKept = 30 * 24 * time.Hour
	// diaryLine is the longest text of an entry, but for the path of a file.
	diaryLine = 600
)

// diary notes what happens in a session in short lines, so that /recap can tell it. The saved
// conversation cannot: a long night is summarized more than once, and the refusals are nowhere else.
// Each session has a file of its own in the state directory of the project. The methods do nothing on
// nil.
type diary struct {
	dir     string
	session func() string
	now     func() time.Time
	clean   func(string) string // leaves out the secrets

	mu    sync.Mutex
	early []happened // from before the session had a name
	swept bool
	still struct { // the wait of agents that stand still, all of them together
		agents int
		since  time.Time
		why    string
	}
}

func (a *app) newDiary(session func() string) *diary {
	return &diary{dir: filepath.Join(a.Workspace.ProjectStateDir, diaryDir), session: session, now: time.Now, clean: func(s string) string { return a.scrubber().Clean(s) }}
}

func (d *diary) file(session string) string { return filepath.Join(d.dir, session+".jsonl") }

// note writes h down. One that cannot be written is lost: no work waits for it.
func (d *diary) note(h happened) {
	if d == nil {
		return
	}
	h.At = cmp.Or(h.At, d.now().UnixMilli())
	h.Why = d.text(h.Why)
	switch h.Kind {
	case diaryFile, diaryBack:
		h.What = d.clean(h.What) // cut, two files deep below the same folder would be one, and nowhere on the disk
	case diaryRefused, diaryLet, diaryRan:
		h.What = d.command(h.What)
	default:
		h.What = d.text(h.What)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.early = append(d.early, h)
	session := d.session()
	if session == "" {
		return
	}
	var lines bytes.Buffer
	for _, h := range d.early {
		if raw, err := json.Marshal(h); err == nil {
			lines.Write(append(raw, '\n'))
		}
	}
	if os.MkdirAll(d.dir, 0o700) != nil {
		return
	}
	if !d.swept {
		d.swept = true
		d.dropOld()
	}
	f, err := os.OpenFile(d.file(session), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, err = f.Write(lines.Bytes())
	size, sizeErr := f.Stat()
	if f.Close() == nil && err == nil {
		d.early = nil
	}
	if sizeErr == nil && size.Size() > diaryMost {
		d.shorten(d.file(session))
	}
}

// shorten leaves the newer half of a file.
func (d *diary) shorten(path string) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) <= diaryMost/2 {
		return
	}
	half := raw[len(raw)-diaryMost/2:]
	_, half, _ = bytes.Cut(half, []byte("\n")) // the first line may be cut
	_ = config.AtomicWriteFile(path, half, 0o600)
}

// forget removes what is written down of a session.
func (d *diary) forget(session string) {
	if d != nil && session != "" {
		_ = os.Remove(d.file(session))
	}
}

// dropOld removes the files that nothing was written to for as long as kode keeps anything of a session.
func (d *diary) dropOld() {
	files, _ := os.ReadDir(d.dir)
	for _, f := range files {
		if info, err := f.Info(); err == nil && info.Mode().IsRegular() && d.now().Sub(info.ModTime()) > diaryKept {
			_ = os.Remove(filepath.Join(d.dir, f.Name()))
		}
	}
}

// text is text as it may stand in the diary: without secrets, in one line, and short.
func (d *diary) text(text string) string {
	return textutil.Cut(oneLine(d.clean(text)), diaryLine, "…")
}

// command is text for what was refused, by which one is told from another: many begin with the same
// long folder. It is cut where it is shown.
func (d *diary) command(text string) string {
	return textutil.Cut(oneLineMax(d.clean(text), diaryLine), diaryLine, "…")
}

// read returns what is written down of a session, the oldest first.
func (d *diary) read(session string) (out []happened) {
	if d == nil || session == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	raw, _ := os.ReadFile(d.file(session)) // there is none before the first entry
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, diaryMost)
	for lines.Scan() {
		var h happened
		if json.Unmarshal(lines.Bytes(), &h) == nil && h.Kind != "" {
			out = append(out, h)
		}
	}
	if d.still.agents > 0 {
		out = append(out, d.standingLocked())
	}
	return out
}

// commitLine is what git says of a commit that it has made.
var commitLine = regexp.MustCompile(`(?m)^\[(\S+)(?: \([^)]*\))? ([0-9a-f]{7,40})\] (.+)$`)

// describedAs is what the agent that call starts is for, in the words of who starts it.
func describedAs(call agent.ToolEvent) string {
	var in struct{ Description string }
	_ = json.Unmarshal([]byte(call.Arguments), &in) // a member of a team has no such call
	return in.Description
}

// keptFrom is what kept a call from being made, "" when it was.
func keptFrom(out tools.CallOutput) string {
	if out.IsError && out.Summary == "denied" {
		return "a rule"
	}
	return out.HeldBy
}

// fileSum tells one content of a file from another.
func fileSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// called notes what is worth telling of a call of a tool, by any agent.
func (d *diary) called(agentName, tool string, args json.RawMessage, out tools.CallOutput) {
	if d == nil {
		return
	}
	by := agentName
	if by == "main" {
		by = ""
	}
	if who := keptFrom(out); who != "" {
		why := out.Content
		if who == tools.HeldByHook { // the model is told more about it first
			why = out.Summary
		}
		if first, rest, _ := strings.Cut(why, "\n"); strings.HasPrefix(first, "exit code ") && strings.TrimSpace(rest) != "" {
			why = strings.TrimSpace(rest)
		}
		what := plainToolLabel(tool, string(args))
		var in struct{ Command string }
		if json.Unmarshal(args, &in) == nil && in.Command != "" { // all of it: the page shows both of its ends
			what = tool + ": " + in.Command
		}
		d.note(happened{Kind: diaryRefused, What: what, Why: ui.FailureReason(why), By: who})
	}
	if out.UserRejected && tool != "ask_user" && tool != "plan_submit" && out.Feedback != ui.NobodyAnswered &&
		!slices.ContainsFunc(refusesItself, func(begin string) bool { return strings.HasPrefix(out.Feedback, begin) }) {
		d.note(happened{Kind: diaryRefused, What: plainToolLabel(tool, string(args)), Why: out.Feedback, By: "you"})
	}
	for _, change := range out.Changes {
		_, added, removed := ui.DiffText(change.OldContent, change.NewContent)
		sum := ""
		if !strings.HasSuffix(change.Path, ".ipynb") { // of which the change has only what a person reads
			sum = fileSum([]byte(change.NewContent))
		}
		d.note(happened{Kind: diaryFile, What: change.Path, By: by, Added: added, Removed: removed, Sum: sum})
	}
	if tool == "bash" && !out.IsError {
		for _, m := range commitLine.FindAllStringSubmatch(out.Content, -1) {
			d.note(happened{Kind: diaryCommit, What: strings.TrimSpace(m[3]), Why: m[2], By: by})
		}
		d.ranAfterAll(args, by)
	}
}

// ranAfterAll notes that the command of args has run, if the last that is known of it is a refusal
// that the user can still undo.
func (d *diary) ranAfterAll(args json.RawMessage, by string) {
	var in struct{ Command string }
	_ = json.Unmarshal(args, &in)
	command := strings.TrimSpace(in.Command)
	for _, h := range slices.Backward(d.read(d.session())) {
		switch {
		case h.Kind == diaryRefused && h.Asked != nil && h.Asked.Action == command:
			d.note(happened{Kind: diaryRan, What: command, By: by})
			return
		case (h.Kind == diaryLet || h.Kind == diaryRan) && h.What == d.command(command):
			return
		}
	}
}

// turnOver notes what a turn has used, and why it broke off, or that more of it comes elsewhere.
func (d *diary) turnOver(took time.Duration, used llm.UsageSummary, err error, more bool) {
	h := happened{Kind: diaryTurn, More: more, Took: took.Milliseconds(), Cost: used.TotalCostUSD, In: used.InputTokens, Cached: used.CachedInputTokens, Out: used.OutputTokens}
	if err != nil {
		h.Why, h.Bad = err.Error(), true
		if _, ok := errors.AsType[*httpclient.StatusError](err); ok {
			h.What = retryReason(err)
		}
	}
	d.note(h)
}

// waits notes that the work stands still for a time, as the provider did not answer.
func (d *diary) waits(long time.Duration, err error) {
	d.note(happened{Kind: diaryWait, Why: retryReason(err), Took: long.Milliseconds()})
}

// pauses notes that the work begins again by itself after such a time, or sooner, with the next words of
// the user.
func (d *diary) pauses(long time.Duration, err error) {
	if d != nil {
		d.note(happened{Kind: diaryWait, Why: retryReason(err), Until: d.now().Add(long).UnixMilli()})
	}
}

// standsStill begins the wait of one agent for a provider, and over ends it. Those of several at the same
// time are one entry, written once the last has ended: it may take all night, and a team has many.
func (d *diary) standsStill(why string) (over func()) {
	if d == nil {
		return func() { /* nobody reads of it */ }
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.still.agents++; d.still.agents == 1 {
		d.still.since = d.now()
	}
	d.still.why = why
	return sync.OnceFunc(func() {
		d.mu.Lock()
		d.still.agents--
		h, last := d.standingLocked(), d.still.agents == 0
		d.mu.Unlock()
		if last {
			d.note(h)
		}
	})
}

// standingLocked is the wait as long as it is now.
func (d *diary) standingLocked() happened {
	now := d.now()
	return happened{At: now.UnixMilli(), Kind: diaryWait, More: d.still.agents > 0, Why: d.text(d.still.why), Took: now.Round(0).Sub(d.still.since.Round(0)).Milliseconds()}
}

// userSaid notes the words of the user, which a judge reads and /recap begins at.
func (a *app) userSaid(text string) {
	a.Authorizer.UserSaid(text)
	if strings.TrimSpace(text) != "" {
		a.diary.note(happened{Kind: diaryTyped, What: text})
	}
}

// watchCalls has the diary see the calls of all agents that work with reg.
func (a *app) watchCalls(reg *tools.Registry) {
	reg.SetWatch(func(agentName, tool string, args json.RawMessage, out tools.CallOutput) {
		a.diary.called(agentName, tool, args, out)
	})
}
