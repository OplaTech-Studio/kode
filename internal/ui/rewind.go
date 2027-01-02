package ui

import (
	"context"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// RewindMode selects what /rewind restores.
type RewindMode uint8

const (
	RewindCancel RewindMode = iota
	RewindBoth
	RewindCodeOnly
	RewindConversationOnly
)

const (
	choiceRewindBoth         Choice = 20
	choiceRewindCode         Choice = 21
	choiceRewindConversation Choice = 22

	maxRewindBodyRows = 16
	rewindShellNote   = "What shell commands changed (bash or !) is not put back."
)

// RewindTurnSummary describes one conversation turn for the /rewind picker.
type RewindTurnSummary struct {
	Turn         int
	Prompt       string
	ChangedFiles int
}

// RewindFileSummary describes one file in the /rewind confirmation dialog.
type RewindFileSummary struct {
	Path       string
	Action     string
	Added      int
	Removed    int
	ModeChange string
	Restorable bool
	Reason     string
	Keeps      bool // the lines that others have changed in it since
}

// RewindConfirmPrompt configures the boxed /rewind confirmation dialog.
type RewindConfirmPrompt struct {
	Turn         int
	Prompt       string
	Mode         RewindMode
	TurnsRemoved int
	Files        []RewindFileSummary
}

// PickRewindTurn shows the session's turns in an arrow-key picker and returns
// the 1-based turn number chosen. ok is false on Esc, EOF, or when headless.
func (p *Prompter) PickRewindTurn(ctx context.Context, turns []RewindTurnSummary) (int, bool, error) {
	if len(turns) == 0 || !p.CanAnswer() {
		return 0, false, nil
	}
	items := make([]PickItem, len(turns))
	for i, t := range turns {
		items[i] = PickItem{Detail: fmt.Sprintf("turn %d", t.Turn), Label: truncateRewindPreview(t.Prompt, 72)}
		if t.ChangedFiles > 0 {
			items[i].Note = formatRewindFileCount(t.ChangedFiles) + " changed"
		}
	}
	idx, ok, err := p.Pick(ctx, "Go back to before which message?", items)
	if err != nil || !ok || idx < 0 || idx >= len(turns) {
		return 0, false, err
	}
	return turns[idx].Turn, true, nil
}

// PickRewindMode asks whether to rewind both code and conversation, code only,
// or conversation only, in a boxed arrow-key dialog. It is for a turn since which there is
// something of both to take back.
func (p *Prompter) PickRewindMode(ctx context.Context, turn RewindTurnSummary, turnsRemoved, totalChangedFiles int) (RewindMode, error) {
	if !p.CanAnswer() {
		return RewindCancel, nil
	}
	defer p.begin("")()

	rows := []string{
		fmt.Sprintf("turn %d: %s", turn.Turn, truncateRewindPreview(turn.Prompt, 72)),
		fmt.Sprintf("since then: %d %s, %s changed", turnsRemoved, textutil.Plural(turnsRemoved, "turn", "turns"), formatRewindFileCount(totalChangedFiles)),
	}
	choice, _, err := p.editor.runDialog(ctx, &approvalDialog{
		title:    fmt.Sprintf("Go back to before turn %d", turn.Turn),
		body:     indented(func(w int) []string { return proseRows(w, rows...) }),
		notes:    []string{rewindShellNote},
		question: "What do you want to rewind?",
		options: []dialogOption{
			{label: "Both code and conversation", choice: choiceRewindBoth},
			{label: "Code only", choice: choiceRewindCode},
			{label: "Conversation only", choice: choiceRewindConversation},
			{label: "Cancel", choice: ChoiceNo},
		},
	})
	if err != nil {
		return RewindCancel, err
	}
	switch choice {
	case choiceRewindBoth:
		return RewindBoth, nil
	case choiceRewindCode:
		return RewindCodeOnly, nil
	case choiceRewindConversation:
		return RewindConversationOnly, nil
	default:
		return RewindCancel, nil
	}
}

// ConfirmRewind shows the planned file changes (with +lines/-lines diff summaries
// and any non-restorable files clearly flagged) and asks for confirmation in a
// boxed arrow-key dialog.
func (p *Prompter) ConfirmRewind(ctx context.Context, req RewindConfirmPrompt) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}
	defer p.begin("")()

	restorable, skipped := 0, 0
	for _, f := range req.Files {
		if f.Restorable {
			restorable++
		} else {
			skipped++
		}
	}

	notes := []string{rewindShellNote}
	if skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d %s cannot be restored and will be left untouched on disk.",
			skipped, textutil.Plural(skipped, "file", "files")))
	}

	yesLabel := "Yes, rewind"
	question := "Do you want to proceed with this rewind?"
	switch req.Mode {
	case RewindBoth:
		switch {
		case restorable > 0 && skipped > 0:
			yesLabel = fmt.Sprintf("Yes, rewind conversation and %d restorable %s", restorable, textutil.Plural(restorable, "file", "files"))
		case restorable > 0:
			yesLabel = fmt.Sprintf("Yes, rewind conversation and %d %s", restorable, textutil.Plural(restorable, "file", "files"))
		default:
			yesLabel = "Yes, rewind conversation (no restorable files)"
		}
	case RewindCodeOnly:
		yesLabel = fmt.Sprintf("Yes, restore %d %s", restorable, textutil.Plural(restorable, "file", "files"))
		question = "Restore workspace files to before this turn?"
	case RewindConversationOnly:
		yesLabel = "Yes, rewind conversation"
		question = "Go back to before this message?"
	}

	choice, _, err := p.editor.runDialog(ctx, &approvalDialog{
		title: fmt.Sprintf("Go back to before turn %d", req.Turn),
		body: indented(func(w int) []string {
			return p.rewindConfirmRows(req, w)
		}),
		maxBody:  maxRewindBodyRows,
		notes:    notes,
		question: question,
		options: []dialogOption{
			{label: yesLabel, choice: ChoiceYes},
			{label: "Cancel", choice: ChoiceNo},
		},
		yesNo: true,
	})
	return err == nil && choice == ChoiceYes, err
}

func (p *Prompter) rewindConfirmRows(req RewindConfirmPrompt, width int) []string {
	var out []string
	if prompt := truncateRewindPreview(req.Prompt, 72); prompt != "" {
		out = append(out, proseRows(width, fmt.Sprintf("turn %d: %s", req.Turn, prompt))...)
	}
	if req.Mode == RewindBoth || req.Mode == RewindConversationOnly {
		if req.TurnsRemoved > 0 {
			out = append(out, proseRows(width, fmt.Sprintf("conversation: remove %d %s",
				req.TurnsRemoved, textutil.Plural(req.TurnsRemoved, "turn", "turns")))...)
		} else {
			out = append(out, proseRows(width, "conversation: compacted earlier turns (history unchanged)")...)
		}
	}
	if len(req.Files) == 0 {
		return append(out, proseRows(width, "files: kode has edited none since then")...)
	}
	if req.Mode == RewindBoth || req.Mode == RewindCodeOnly {
		for _, f := range req.Files {
			out = append(out, p.formatRewindFileRow(f, width)...)
		}
		return out
	}
	return append(out, proseRows(width, "files: stay as they are")...)
}

func (p *Prompter) formatRewindFileRow(f RewindFileSummary, width int) []string {
	safePath := oneLine(f.Path)
	if !f.Restorable {
		reason := oneLine(f.Reason)
		if reason == "" {
			reason = "modified outside kode's file tools"
		}
		line := fmt.Sprintf("skip     %s  (not restorable: %s)", safePath, reason)
		rows := wrapCells(line, width)
		for i, r := range rows {
			rows[i] = p.styles.Warn(r)
		}
		return rows
	}

	action := oneLine(f.Action)
	if action == "" {
		action = "restore"
	}
	tag := fmt.Sprintf("%-8s ", action)

	var plainMeta []string
	var styledMeta []string
	if f.Added > 0 {
		s := fmt.Sprintf("+%d", f.Added)
		plainMeta = append(plainMeta, s)
		styledMeta = append(styledMeta, p.styles.DiffAdd(s))
	}
	if f.Removed > 0 {
		s := fmt.Sprintf("-%d", f.Removed)
		plainMeta = append(plainMeta, s)
		styledMeta = append(styledMeta, p.styles.DiffDel(s))
	}
	if f.Keeps {
		const keeps = "what others changed since stays"
		plainMeta = append(plainMeta, keeps)
		styledMeta = append(styledMeta, p.styles.Dim(keeps))
	}
	if mc := oneLine(f.ModeChange); mc != "" {
		plainMeta = append(plainMeta, mc)
		styledMeta = append(styledMeta, p.styles.Dim(mc))
	}

	if p.styles.NoColor() || len(styledMeta) == 0 {
		line := tag + safePath
		if len(plainMeta) > 0 {
			line += "  (" + strings.Join(plainMeta, " ") + ")"
		}
		return wrapCells(line, width)
	}

	suffix := "  (" + strings.Join(styledMeta, " ") + ")"
	plainLen := len(tag) + visibleWidth(safePath) + 4 + len(strings.Join(plainMeta, " "))
	if plainLen <= width {
		return []string{p.styles.Bold(tag) + safePath + suffix}
	}
	line := tag + safePath + "  (" + strings.Join(plainMeta, " ") + ")"
	return wrapCells(line, width)
}

func formatRewindFileCount(n int) string {
	return fmt.Sprintf("%d %s", n, textutil.Plural(n, "file", "files"))
}

func truncateRewindPreview(s string, maxRunes int) string {
	clean := oneLine(s)
	if clean == "" {
		return "(empty prompt)"
	}
	runes := []rune(clean)
	if len(runes) > maxRunes && maxRunes > 1 {
		return string(runes[:maxRunes-1]) + "…"
	}
	return clean
}
