package ui

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// PageQuestion is what kode asks a person, as another screen than its terminal shows it: an
// approval with all that it is about, or the questions of the agent.
type PageQuestion struct {
	ID    string      `json:"id"`
	Kind  string      `json:"kind,omitempty"`  // what kind of approval this is, e.g. command, edit, delete, move, plan
	Title string      `json:"title"`           // what the question is about, for a list
	From  string      `json:"from,omitempty"`  // what stands above the question, such as the path of a file
	Asks  string      `json:"asks,omitempty"`  // the question itself
	Body  []PageBlock `json:"body,omitempty"`  // all of what is asked about
	Whole bool        `json:"whole,omitempty"` // a yes counts once the end of Body was on the screen
	Notes []string    `json:"notes,omitempty"`
	Ends  int64       `json:"ends,omitempty"`  // when it is refused without an answer, in milliseconds
	Again bool        `json:"again,omitempty"` // instead the second model is asked again then
	// Options are the answers, the refusal last. Without any the question is one of Parts.
	Options []PageOption  `json:"options,omitempty"`
	Parts   []AskQuestion `json:"parts,omitempty"`
	// Lines and Files are how much Body holds: diff lines and files for an edit, lines for a
	// command or other code body.
	Lines int `json:"lines,omitempty"`
	Files int `json:"files,omitempty"`
	// Digest stands for all of the above. An answer has it back, so that it counts only for
	// what was shown.
	Digest string `json:"digest"`
}

// The kinds of a PageQuestion, so another screen does not guess from the body or wording.
const (
	PageKindCommand = "command"
	PageKindEdit    = "edit"
	PageKindDelete  = "delete"
	PageKindMove    = "move"
	PageKindPlan    = "plan"
)

// PageOption is an answer to an approval.
type PageOption struct {
	Number int    `json:"n"` // which an answer has
	Label  string `json:"label"`
	Yes    bool   `json:"yes,omitempty"`
	Note   bool   `json:"note,omitempty"` // it may say what to do instead
}

// OutsideAnswer is an answer that did not come from the terminal.
type OutsideAnswer struct {
	Digest  string      `json:"digest"` // of the question that was shown
	Option  int         `json:"option"` // the number of the option of an approval
	Note    string      `json:"note,omitempty"`
	Answers []AskAnswer `json:"answers,omitempty"` // to the questions of the agent
	// Until is when whoever sent it is told that it did not arrive, in milliseconds: it does not
	// count from then on, 0 for never.
	Until int64 `json:"until,omitempty"`
}

// PageDiffLine is a line of a change. Kind is "a" for one that is new, "d" for one that goes,
// "m" for a remark and "" for one that stays.
type PageDiffLine struct {
	Kind   string `json:"k,omitempty"`
	Number int    `json:"n,omitempty"`
	Text   string `json:"t"`
}

// maxPageQuestion bounds what is sent of a question. One that is larger can only be refused
// where not all of it is seen.
const maxPageQuestion = 600 << 10

// Of a question that is too large so much of each of its other texts stays, and so many notes.
const (
	maxPageText  = 2 << 10
	maxPageNotes = 8
)

// NoAnswers is the option by which the questions of the agent are left without an answer, where they
// cannot be shown.
const NoAnswers = -1

const tooLongForPage = "This is too long to show here. Look at it in the terminal; here it can only be refused."

// Signed is q with its digest, and without what makes it too large.
func (q PageQuestion) Signed() PageQuestion {
	q.Digest = ""
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > maxPageQuestion {
		if len(q.Parts) > 0 {
			q.Options = []PageOption{{Number: NoAnswers, Label: "No"}}
		}
		q.Body, q.Parts, q.Options = nil, nil, q.Options[max(0, len(q.Options)-1):]
		q.Notes = append([]string{tooLongForPage}, q.Notes[:min(len(q.Notes), maxPageNotes)]...)
		for _, text := range []*string{&q.Title, &q.From, &q.Asks} {
			*text = textutil.Cut(*text, maxPageText, "…")
		}
		for i := range q.Notes {
			q.Notes[i] = textutil.Cut(q.Notes[i], maxPageText, "…")
		}
		raw, _ = json.Marshal(q)
	}
	sum := sha256.Sum256(raw)
	q.Digest = hex.EncodeToString(sum[:])
	return q
}

var styleCodes = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// pageCols is wide enough that no row of a dialog wraps.
const pageCols = 1 << 20

const (
	// A page folds an edit with more than one file or more than so many diff lines, and a command
	// with more than so many lines (or one line long enough to wrap past them).
	pageFoldEditLines    = 12
	pageFoldCommandLines = 4
	pageFoldCommandRunes = 160
)

// bodyShape counts the lines and files of blocks and reports whether a page would fold them.
func bodyShape(blocks []PageBlock) (lines, files int, folds bool) {
	var codeLines, diffLines int
	longLine := false
	for _, b := range blocks {
		switch b.Kind {
		case pageDiff:
			files++
			for _, l := range b.Diff {
				if l.Kind != "m" {
					diffLines++
				}
				if utf8.RuneCountInString(l.Text) > pageFoldCommandRunes {
					longLine = true
				}
			}
		case pageCode:
			codeLines += len(b.Lines)
			for _, row := range b.Lines {
				if spanRunes(row) > pageFoldCommandRunes {
					longLine = true
				}
			}
		}
	}
	if files > 0 {
		return diffLines, files, files > 1 || diffLines > pageFoldEditLines || longLine
	}
	return codeLines, 0, codeLines > pageFoldCommandLines || longLine
}

func spanRunes(spans []PageSpan) (n int) {
	for _, s := range spans {
		n += utf8.RuneCountInString(s.Text)
	}
	return n
}

// forPage is d as another screen shows it.
func (d *approvalDialog) forPage() PageQuestion {
	q := PageQuestion{Kind: d.kind, Title: SingleLineTermSafe(d.title), From: d.from, Asks: d.asks, Whole: d.whole}
	if d.asks == "" {
		q.From, q.Asks = q.Title, SingleLineTermSafe(shortQuestion(d.question))
	}
	if !d.ends.IsZero() {
		q.Ends, q.Again = d.ends.UnixMilli(), d.later
	}
	for _, note := range d.notes {
		if strings.HasPrefix(note, withoutAnswer) { // the page counts down to Ends
			continue
		}
		q.Notes = append(q.Notes, sentence(SingleLineTermSafe(strings.TrimPrefix(note, becausePrefix))))
	}
	switch {
	case d.blocks != nil:
		q.Body = d.blocks()
	case d.body != nil:
		code := PageBlock{Kind: pageCode}
		for _, row := range d.body(pageCols) {
			code.Lines = append(code.Lines, []PageSpan{{Text: strings.TrimPrefix(styleCodes.ReplaceAllString(row, ""), "  ")}})
		}
		q.Body = []PageBlock{code}
	}
	lines, files, folds := bodyShape(q.Body)
	q.Lines, q.Files, q.Whole = lines, files, q.Whole || folds
	for i, o := range d.options {
		q.Options = append(q.Options, PageOption{Number: i, Label: o.label, Yes: o.choice != ChoiceNo, Note: o.feedback})
	}
	return q.Signed()
}

// shortQuestion is a question as a small screen has room for it.
func shortQuestion(question string) string {
	return sentence(strings.TrimPrefix(question, "Do you want to "))
}

// sentence begins text with a capital.
func sentence(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return ""
	}
	return string(unicode.ToUpper(first)) + text[size:]
}

// commandBlocks are a command as it is, with its line breaks.
func commandBlocks(command string) []PageBlock {
	b := PageBlock{Kind: pageCode}
	for line := range strings.SplitSeq(command, "\n") {
		b.Lines = append(b.Lines, []PageSpan{{Text: TermSafe(line)}})
	}
	return []PageBlock{b}
}

// diffBlocks are the changes to files, each line of them.
func diffBlocks(files ...FileDiff) (out []PageBlock) {
	for _, f := range files {
		b := PageBlock{Kind: pageDiff, Says: TermSafe(f.Path)}
		for _, l := range changedLines(f.OldContent, f.NewContent) {
			b.Diff = append(b.Diff, PageDiffLine{Kind: map[diffOpKind]string{diffInsert: "a", diffDelete: "d", diffMeta: "m"}[l.kind], Number: l.num, Text: TermSafe(expandTabs(l.text))})
		}
		out = append(out, b)
	}
	return out
}

// PatchBlock is the change of one file for another screen, from the lines of a patch.
func PatchBlock(heading string, lines []string) PageBlock {
	b := PageBlock{Kind: pageDiff, Says: TermSafe(heading)}
	was, is := 0, 0 // the next lines of the old and the new file, 0 outside a hunk
	for _, line := range lines {
		one := PageDiffLine{Kind: "m", Text: line}
		switch sign := (line + "m")[0]; {
		case sign == '@':
			was, is = hunkStart(line)
			if len(b.Diff) == 0 {
				continue
			}
			one.Text = "…"
		case was+is == 0:
		case sign == '+':
			one = PageDiffLine{Kind: "a", Number: is, Text: line[1:]}
			is++
		case sign == '-':
			one = PageDiffLine{Kind: "d", Number: was, Text: line[1:]}
			was++
		case sign == ' ':
			one = PageDiffLine{Number: is, Text: line[1:]}
			was, is = was+1, is+1
		}
		one.Text = TermSafe(expandTabs(one.Text))
		b.Diff = append(b.Diff, one)
	}
	return b
}

// askOutside runs ask, which puts a question in the terminal, and tells onWait of it. The
// answer that comes first counts: outside is one that did not come from the terminal.
func (e *Editor) askOutside(ctx context.Context, w Wait, ask func(ctx context.Context) error) (outside *OutsideAnswer, err error) {
	if e.onWait == nil {
		return nil, ask(ctx)
	}
	answers, done := e.onWait(w)
	defer done()
	asking, stop := context.WithCancel(ctx)
	defer stop()
	from := make(chan OutsideAnswer, 1)
	var looking sync.WaitGroup
	looking.Go(func() {
		defer crash.Recover()
		select {
		case a := <-answers:
			from <- a
			stop()
		case <-asking.Done():
		}
	})
	err = ask(asking)
	stop()
	looking.Wait()
	select {
	case a := <-from:
		if errors.Is(err, context.Canceled) && ctx.Err() == nil { // and no answer in the terminal was sooner
			e.quiet.attention.typed() // somebody is there
			return &a, nil
		}
	default:
	}
	return nil, err
}

// planQuestion is a plan that waits for the word of the user, as it is now.
func planQuestion(src ArtifactSource, modes []PlanModeChoice) PageQuestion {
	q := PageQuestion{Kind: PageKindPlan, Title: "Review the plan", Asks: "Go on with this plan?"}
	no := PageOption{Number: len(modes), Label: "No, and tell kode what to do differently", Note: true}
	info, err := src.Info()
	var text string
	if err == nil {
		text, err = src.Content(info.Revision)
	}
	if err != nil {
		q.Notes, q.Options = []string{"It cannot be read: " + SingleLineTermSafe(err.Error())}, []PageOption{no}
		return q.Signed()
	}
	q.From, q.Body = SingleLineTermSafe(info.Name), NewPages().Blocks(text, false)
	if len(q.Body) > 0 {
		q.Whole = true
	}
	if info.Approving != "" {
		q.Notes = []string{SingleLineTermSafe(info.Approving)}
	}
	for i, m := range modes {
		if m.Mode != bypassMode { // which is not to be had from another screen
			q.Options = append(q.Options, PageOption{Number: i, Label: m.Label, Yes: true})
		}
	}
	q.Options = append(q.Options, no)
	return q.Signed()
}

const bypassMode = "bypassPermissions"

// planDecision is what an answer from outside says about the plan of src.
func planDecision(a OutsideAnswer, src ArtifactSource, modes []PlanModeChoice) ArtifactDecision {
	q := planQuestion(src, modes)
	if a.Digest != q.Digest {
		return ArtifactDecision{Action: ArtifactReject, Reason: "The plan changed while I was reading it. Submit it again."}
	}
	if q.Says(a.Option) {
		return ArtifactDecision{Action: ArtifactApprove, Mode: modes[a.Option].Mode}
	}
	return ArtifactDecision{Action: ArtifactReject, Reason: strings.TrimSpace(a.Note)}
}

// outsideAnswer is what an answer from outside chooses in d, which was shown there as q. One
// that was not to be had there is the refusal.
func (d *approvalDialog) outsideAnswer(q PageQuestion, a OutsideAnswer) dialogAnswer {
	if q.Says(a.Option) {
		return dialogAnswer{choice: d.options[a.Option].choice}
	}
	return dialogAnswer{choice: d.options[d.noOption()].choice, note: strings.TrimSpace(a.Note)}
}

// Says reports whether n is an answer of q that says yes.
func (q PageQuestion) Says(n int) bool {
	return slices.ContainsFunc(q.Options, func(o PageOption) bool { return o.Yes && o.Number == n })
}

// fileDiffs are the files that an edit changes.
func (req EditPrompt) fileDiffs() []FileDiff {
	return append([]FileDiff{{Path: req.Path, OldContent: req.OldContent, NewContent: req.NewContent}}, req.Also...)
}

// pageBody is what an edit does, for another screen.
func (req EditPrompt) pageBody() []PageBlock {
	if req.NewPath != "" {
		return commandBlocks(fmt.Sprintf("%s\nto %s", req.Path, req.NewPath))
	}
	return diffBlocks(req.fileDiffs()...)
}

// pageKind is the kind of an edit approval for another screen.
func (req EditPrompt) pageKind() string {
	if req.NewPath != "" {
		return PageKindMove
	}
	switch strings.TrimSpace(req.Operation) {
	case "delete_file":
		return PageKindDelete
	case "move_file":
		return PageKindMove
	default:
		return PageKindEdit
	}
}

// pageKind is the kind of a shell approval for another screen.
func (req ShellPrompt) pageKind() string {
	if req.Into != "" {
		return ""
	}
	return PageKindCommand
}

// askTitle is what a list of sessions says of questions.
func askTitle(req AskPrompt) string { return cmp.Or(req.Questions[0].Header, "Question") }
