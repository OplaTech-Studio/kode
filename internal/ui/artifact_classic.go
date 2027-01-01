package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Dialog answers of the classic artifact dialog beyond yes and no. Each
// option carries its own Choice so the answer names the option.
const (
	choicePlanMode Choice = 16 + iota // + index into planModes
	choiceComment  Choice = 32
	choiceChanges  Choice = 33
	choiceSend     Choice = 34
)

// classicArtifact prints the artifact with line numbers and its comments,
// then asks in a dialog: for a plan, approve in one of the three modes, add
// a comment by line number, request changes or say why not; for a document,
// add a comment, send those that kode has not seen, or close.
func (p *Prompter) classicArtifact(ctx context.Context, src ArtifactSource, review bool) (ArtifactDecision, error) {
	info, err := src.Info()
	if err != nil {
		return ArtifactDecision{}, err
	}
	text, err := src.Content(info.Revision)
	if err != nil {
		return ArtifactDecision{}, err
	}
	comments, err := src.Comments()
	if err != nil {
		return ArtifactDecision{}, err
	}
	p.printArtifact(info, text, comments)
	ask := p.editor.runDialog
	if review {
		ask = p.editor.showDialog // ViewArtifact has told of the plan
	}
	isPlan := info.Kind == "plan"
	for {
		open := unseen(comments)
		question, start := "Comment on this document?", 0
		modes, first := p.planModes()
		if isPlan {
			start = first
			question = strings.TrimSpace("Approve this plan? " + info.Approving)
		}
		choice, feedback, err := ask(ctx, &approvalDialog{
			title:    info.heading() + " · " + info.Name + " · " + info.facts(info.Revision),
			question: question,
			options:  classicArtifactOptions(info, modes, review, open),
			start:    start,
		})
		if err != nil {
			if !review && errors.Is(err, ErrInputInterrupted) {
				return ArtifactDecision{Action: ArtifactClosed, Interrupted: true}, nil
			}
			return ArtifactDecision{}, err
		}
		switch {
		case choice >= choicePlanMode && int(choice-choicePlanMode) < len(modes):
			return ArtifactDecision{Action: ArtifactApprove, Mode: modes[choice-choicePlanMode].Mode}, nil
		case choice == choiceChanges:
			if open == 0 {
				p.note("no open comments to send: add one first")
				continue
			}
			return ArtifactDecision{Action: ArtifactRequestChanges}, nil
		case choice == choiceSend:
			return ArtifactDecision{Action: ArtifactSendComments}, nil
		case choice == choiceComment:
			if err := p.classicComment(ctx, src, info, text); err != nil {
				return ArtifactDecision{}, err
			}
			if comments, err = src.Comments(); err != nil {
				return ArtifactDecision{}, err
			}
			continue
		}
		if isPlan && (review || feedback != "") {
			return ArtifactDecision{Action: ArtifactReject, Reason: feedback}, nil
		}
		return ArtifactDecision{Action: ArtifactClosed}, nil
	}
}

// classicArtifactOptions are the answers for an artifact with open comments that kode
// has not seen.
func classicArtifactOptions(info ArtifactInfo, modes []PlanModeChoice, review bool, open int) (opts []dialogOption) {
	last := dialogOption{label: "Done", choice: ChoiceNo}
	if info.Kind == "plan" {
		for i, c := range modes {
			opts = append(opts, dialogOption{label: c.Label, choice: choicePlanMode + Choice(i)})
		}
		last = dialogOption{label: "No, keep planning (tell kode why)", choice: ChoiceNo, feedback: true}
	}
	opts = append(opts, dialogOption{label: "Add a comment (by line number)", choice: choiceComment})
	comments := fmt.Sprintf("%d %s", open, textutil.Plural(open, "comment", "comments"))
	switch {
	case info.waits(review):
		opts = append(opts, dialogOption{label: "Request changes (" + comments + ")", choice: choiceChanges})
	case open > 0:
		opts = append(opts, dialogOption{label: "Send " + comments + " to kode", choice: choiceSend})
	}
	return append(opts, last)
}

// classicComment asks for a line range and the comment, and saves it.
func (p *Prompter) classicComment(ctx context.Context, src ArtifactSource, info ArtifactInfo, text string) error {
	last := strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1
	val, ok, err := p.readWithDefault(ctx, fmt.Sprintf("Lines (1-%d, e.g. 12 or 12-15)", last), "")
	if err != nil || !ok {
		return err
	}
	s, e, ok := parseLineRange(val, last)
	if !ok {
		p.note(fmt.Sprintf("lines must be N or N-M between 1 and %d", last))
		return nil
	}
	body, ok, err := p.readWithDefault(ctx, "Comment", "")
	if err != nil || !ok || strings.TrimSpace(body) == "" {
		return err
	}
	// A comment that cannot be saved is reported and the dialog goes on.
	msg := "comment saved on " + lineRef(s, e)
	if addErr := src.AddComment(ArtifactComment{Revision: info.Revision, LineStart: s, LineEnd: e, Body: body, Author: "user"}); addErr != nil {
		msg = "comment not saved: " + addErr.Error()
	}
	p.note(msg)
	return nil
}

func (p *Prompter) note(text string) {
	_, _ = io.WriteString(p.out, "  "+p.styles.Dim(oneLine(text))+"\n")
}

func lineRef(s, e int) string {
	if e > s {
		return fmt.Sprintf("lines %d-%d", s, e)
	}
	return fmt.Sprintf("line %d", s)
}

// parseLineRange reads "12" or "12-15" within 1..last.
func parseLineRange(s string, last int) (start, end int, ok bool) {
	a, b, isRange := strings.Cut(strings.TrimSpace(s), "-")
	start, err := strconv.Atoi(strings.TrimSpace(a))
	end = start
	if err == nil && isRange {
		end, err = strconv.Atoi(strings.TrimSpace(b))
	}
	if err != nil || start < 1 || end < start || end > last {
		return 0, 0, false
	}
	return start, end, true
}

// printArtifact prints the rendered artifact with line numbers and comment
// markers, then its open comments.
func (p *Prompter) printArtifact(info ArtifactInfo, text string, comments []ArtifactComment) {
	cols := defaultTermWidth
	if c, _, err := p.editor.tty.Size(); err == nil && c > 20 {
		cols = c
	}
	st := p.styles
	var b strings.Builder
	b.WriteString("  " + st.Bold(oneLine(info.Name)) + st.Dim(" · "+info.facts(info.Revision)) + "\n\n")
	b.WriteString(strings.Join(artifactPrintRows(st, info.Kind, text, comments, info.Revision, cols-1), "\n"))
	b.WriteString("\n")
	var open []string
	for _, c := range comments {
		if c.Revision == info.Revision && !c.Resolved {
			open = append(open, fmt.Sprintf("    [%s] %s", lineRef(c.LineStart, c.LineEnd), oneLine(c.Body)))
		}
	}
	if len(open) > 0 {
		b.WriteString("\n  " + st.Bold("Comments") + "\n" + strings.Join(open, "\n") + "\n")
	}
	_, _ = io.WriteString(p.out, b.String()+"\n")
}

// artifactPrintRows lays text out with the viewer's gutter (comment count,
// line number) for classic output.
func artifactPrintRows(st Styles, kind, text string, comments []ArtifactComment, rev, width int) []string {
	body, rowUnit, units := layoutOf(st, kind, text, width-artifactGutter)
	out := make([]string, len(body))
	for r, row := range body {
		u := units[rowUnit[r]]
		mark, num := "   ", "    "
		if r == u.row0 {
			n := 0
			for _, c := range comments {
				if c.Revision == rev && !c.Resolved && c.LineStart >= u.start && c.LineStart <= u.end {
					n++
				}
			}
			if n > 0 {
				mark = st.Warn(countMark(n))
			}
			if !u.blank {
				num = st.Dim(fmt.Sprintf("%4d", u.start))
			}
		}
		out[r] = clipStyled("  "+mark+num+" "+row, width)
	}
	return out
}

// ChoosePlanMode asks which mode an approved plan continues in; ok is false
// when the user cancelled.
func (p *Prompter) ChoosePlanMode(ctx context.Context, name string) (mode string, ok bool, err error) {
	if !p.CanAnswer() {
		return "", false, nil
	}
	ctx, closeList := p.openList(ctx, false)
	defer closeList(&err)
	modes, first := p.planModes()
	opts := make([]dialogOption, 0, len(modes)+1)
	for i, c := range modes {
		opts = append(opts, dialogOption{label: c.Label, choice: choicePlanMode + Choice(i)})
	}
	opts = append(opts, dialogOption{label: "Cancel", choice: ChoiceNo})
	choice, _, err := p.editor.runDialog(ctx, &approvalDialog{
		title:    "Approve plan · " + name,
		question: "Continue with:",
		options:  opts,
		start:    first,
	})
	if err != nil {
		if errors.Is(err, ErrInputInterrupted) {
			return "", false, nil
		}
		return "", false, err
	}
	if choice < choicePlanMode || int(choice-choicePlanMode) >= len(modes) {
		return "", false, nil
	}
	return modes[choice-choicePlanMode].Mode, true, nil
}
