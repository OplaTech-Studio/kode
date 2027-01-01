package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	sgrInverse        = "\x1b[7m"
	customOptionLabel = "Type something else"
)

// AskOption is one selectable choice inside an AskQuestion.
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskQuestion represents one question tab inside an interactive AskPrompt.
type AskQuestion struct {
	Header      string      `json:"header,omitempty"`
	Question    string      `json:"question"`
	Options     []AskOption `json:"options,omitempty"`
	MultiSelect bool        `json:"multi,omitempty"`
}

// AskPrompt configures an interactive multi-tab question dialog (Claude Code style).
type AskPrompt struct {
	Questions []AskQuestion
}

// AskAnswer captures the user's selected option(s) or custom typed text for one question.
type AskAnswer struct {
	Header   string   `json:"header,omitempty"`
	Question string   `json:"question"`
	Selected []string `json:"selected,omitempty"`
	Custom   string   `json:"custom,omitempty"`
}

// Text is the answer in one line: what is ticked, and what the user wrote.
func (a AskAnswer) Text() string {
	if a.Custom == "" {
		return strings.Join(a.Selected, ", ")
	}
	return strings.Join(append(slices.Clone(a.Selected), a.Custom), ", ")
}

// AskResult reports all answers submitted by the user, or Cancelled when Esc/Ctrl+C/headless.
type AskResult struct {
	Answers   []AskAnswer
	Cancelled bool
	Headless  bool
	Away      bool // nobody answered in time
}

// AskUser renders an inline Claude Code-style Ask widget with question tabs,
// numbered options + descriptions, automatic "Type something else" custom input,
// multi-select checkboxes, and a Submit review tab for multi-question prompts.
func (p *Prompter) AskUser(ctx context.Context, req AskPrompt) (AskResult, error) {
	if len(req.Questions) == 0 {
		return AskResult{Cancelled: true}, nil
	}
	if !CanAsk(ctx, p) {
		return AskResult{Cancelled: true, Headless: true}, nil
	}

	p.lockQueue()
	defer p.queueMu.Unlock()
	defer p.activity.hold("main")()

	ask := p.editor.runAskSession
	if p.editor.onWait != nil {
		ask = p.editor.askElsewhereToo
	}
	var res AskResult
	nobody, err := p.attended(ctx, p.patience(ctx), func(ctx context.Context) (err error) {
		res, err = ask(ctx, req)
		return err
	})
	if nobody {
		return AskResult{Cancelled: true, Away: true}, err
	}
	return res, err
}

type askTabState struct {
	q         AskQuestion
	header    string
	cursor    int          // 0..len(Options) where len(Options) is "Type something else"
	chosen    map[int]bool // selected option indices (len 1 for single-select, >=0 for multi-select)
	custom    textField    // typed text when "Type something else" is active/filled
	useCustom bool
}

func (s *askTabState) answered() bool {
	if s.useCustom && strings.TrimSpace(s.custom.String()) != "" {
		return true
	}
	return len(s.chosen) > 0
}

func (s *askTabState) answerSummary() string { return s.toAnswer().Text() }

func (s *askTabState) toAnswer() AskAnswer {
	ans := AskAnswer{
		Header:   s.header,
		Question: s.q.Question,
	}
	if s.useCustom {
		ans.Custom = strings.TrimSpace(s.custom.String())
	}
	for i, opt := range s.q.Options {
		if s.chosen[i] {
			ans.Selected = append(ans.Selected, opt.Label)
		}
	}
	return ans
}

type askSession struct {
	editor    *Editor
	tabs      []*askTabState
	multiTab  bool // true when len(tabs) > 1 (adds trailing Submit tab)
	activeTab int  // 0..len(tabs)-1, or len(tabs) for Submit tab
	typing    bool // true when editing "Type something else" inline
	notice    string
	early     int // how many keys came too soon since one counted
	frame     inlineFrame
}

func (e *Editor) runAskSession(ctx context.Context, req AskPrompt) (AskResult, error) {
	e.waitForPause(ctx)
	e.lockInput()
	defer e.unlockInput()

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return AskResult{Cancelled: true}, err
	}
	defer restore()

	defer func() { _, _ = io.WriteString(e.out, showCursor) }()

	tabs := make([]*askTabState, len(req.Questions))
	for i, q := range req.Questions {
		hdr := strings.TrimSpace(q.Header)
		if hdr == "" {
			hdr = fmt.Sprintf("Q%d", i+1)
		}
		tabs[i] = &askTabState{
			q:      q,
			header: hdr,
			chosen: make(map[int]bool),
		}
	}

	s := &askSession{
		editor:   e,
		tabs:     tabs,
		multiTab: len(tabs) > 1,
		frame:    inlineFrame{out: e.out},
	}
	e.questionOpens()
	s.redraw()
	e.questionShown()

	for {
		if err := ctx.Err(); err != nil {
			s.erase()
			return AskResult{Cancelled: true}, err
		}

		ev, readErr := e.readAnswer(e.readInputEvent, s)
		if readErr != nil {
			s.erase()
			if errors.Is(readErr, io.EOF) {
				return AskResult{Cancelled: true}, nil
			}
			return AskResult{Cancelled: true}, readErr
		}

		done, res, actErr := s.handleEvent(ev)
		if done {
			s.erase()
			if !res.Cancelled {
				s.printFinalSummary(res)
			}
			return res, actErr
		}
		s.redraw()
	}
}

func (s *askSession) ownField() bool { return s.typing }

// takes is for the numbers of the answers and the blank that ticks one.
func (s *askSession) takes(text string) bool { return onlyDigits(text) }

// says takes a message for the answer: the one with that text, else the user's own words.
// A command is neither.
func (s *askSession) says(message string) (ev inputEvent, answer string) {
	message = strings.TrimSpace(message)
	if s.isSubmitTab() || message == "" || textutil.IsCommand(message) || strings.HasPrefix(message, BashPrefix) {
		return ev, ""
	}
	tab := s.tabs[s.activeTab]
	for i, opt := range tab.q.Options {
		if !tab.q.MultiSelect && strings.EqualFold(opt.Label, message) {
			return inputEvent{kind: keyText, text: strconv.Itoa(i + 1)}, opt.Label
		}
	}
	return inputEvent{kind: keyPaste, text: message}, shorten(message, maxSaidCols)
}

// maxSaidCols is how much of an answer in the user's own words is named under it.
const maxSaidCols = 40

func (s *askSession) keysWent(early int) {
	if s.early += early; early > 0 {
		s.notice = earlyNote(s.early)
	}
	s.redraw()
}

func (s *askSession) totalTabs() int {
	if s.multiTab {
		return len(s.tabs) + 1 // +1 for Submit tab
	}
	return len(s.tabs)
}

func (s *askSession) isSubmitTab() bool {
	return s.multiTab && s.activeTab == len(s.tabs)
}

func (s *askSession) handleEvent(ev inputEvent) (bool, AskResult, error) {
	s.notice, s.early = "", 0
	if ev.kind == keyCtrlC {
		return true, AskResult{Cancelled: true}, ErrInputInterrupted
	}
	if ev.kind == keyCtrlD {
		return true, AskResult{Cancelled: true}, nil
	}

	if s.typing {
		return s.handleTypingEvent(ev)
	}

	switch ev.kind {
	case keyEscape:
		return true, AskResult{Cancelled: true}, nil

	case keyLeft, keyShiftTab:
		if n := s.totalTabs(); n > 1 {
			s.activeTab = (s.activeTab + n - 1) % n
		}
		return false, AskResult{}, nil

	case keyRight, keyTab:
		if n := s.totalTabs(); n > 1 {
			s.activeTab = (s.activeTab + 1) % n
		}
		return false, AskResult{}, nil

	case keyUp:
		if !s.isSubmitTab() {
			tab := s.tabs[s.activeTab]
			optCount := len(tab.q.Options) + 1 // +1 for "Type something else"
			tab.cursor = (tab.cursor + optCount - 1) % optCount
		}
		return false, AskResult{}, nil

	case keyDown:
		if !s.isSubmitTab() {
			tab := s.tabs[s.activeTab]
			optCount := len(tab.q.Options) + 1
			tab.cursor = (tab.cursor + 1) % optCount
		}
		return false, AskResult{}, nil

	case keyText:
		// Quick presses can come as one text. Of several answers each counts; where
		// one ends the question, a text would answer the next questions too.
		if s.isSubmitTab() || !s.tabs[s.activeTab].q.MultiSelect {
			return s.handleNavigationText(ev.text)
		}
		for _, key := range ev.text {
			if done, res, err := s.handleNavigationText(string(key)); done || s.typing {
				return done, res, err
			}
		}
		return false, AskResult{}, nil

	case keyEnter:
		return s.handleEnter()

	case keyPaste: // an answer in the user's own words, see says
		tab := s.tabs[s.activeTab]
		tab.cursor, s.typing = len(tab.q.Options), true
		tab.custom.set("")
		if _, _, _ = s.handleTypingEvent(ev); s.notice != "" { // too long
			return false, AskResult{}, nil
		}
		return s.handleTypingEvent(inputEvent{kind: keyEnter})
	}
	return false, AskResult{}, nil
}

func (s *askSession) handleNavigationText(text string) (bool, AskResult, error) {
	if s.isSubmitTab() {
		return false, AskResult{}, nil
	}
	tab := s.tabs[s.activeTab]
	customIdx := len(tab.q.Options)

	// Space toggles selection in multi-select mode (or starts custom typing on last row).
	if text == " " {
		if tab.cursor == customIdx {
			s.typing = true
			return false, AskResult{}, nil
		}
		if tab.q.MultiSelect {
			if tab.chosen[tab.cursor] {
				delete(tab.chosen, tab.cursor)
			} else {
				tab.chosen[tab.cursor] = true
			}
		}
		return false, AskResult{}, nil
	}

	// Direct digit shortcut 1..9 picks or jumps to that numbered option.
	if len(text) == 1 && text[0] >= '1' && text[0] <= '9' {
		idx := int(text[0] - '1')
		if idx <= customIdx {
			tab.cursor = idx
			if idx == customIdx {
				s.typing = true
				return false, AskResult{}, nil
			}
			if tab.q.MultiSelect {
				if tab.chosen[idx] {
					delete(tab.chosen, idx)
				} else {
					tab.chosen[idx] = true
				}
				return false, AskResult{}, nil
			}
			return s.selectSingleAndAdvance(tab, idx)
		}
	}
	return false, AskResult{}, nil
}

func (s *askSession) handleEnter() (bool, AskResult, error) {
	if s.isSubmitTab() {
		for i, tab := range s.tabs {
			if !tab.answered() {
				s.activeTab = i
				s.notice = "answer remaining question(s) before submitting"
				return false, AskResult{}, nil
			}
		}
		return true, s.buildResult(), nil
	}

	tab := s.tabs[s.activeTab]
	customIdx := len(tab.q.Options)

	if tab.cursor == customIdx {
		s.typing = true
		return false, AskResult{}, nil
	}

	if tab.q.MultiSelect {
		if !tab.answered() {
			// Pressing Enter with nothing toggled yet selects the highlighted option.
			tab.chosen[tab.cursor] = true
		}
		return s.advanceOrSubmit()
	}

	return s.selectSingleAndAdvance(tab, tab.cursor)
}

func (s *askSession) selectSingleAndAdvance(tab *askTabState, idx int) (bool, AskResult, error) {
	clear(tab.chosen)
	tab.chosen[idx] = true
	tab.useCustom = false
	return s.advanceOrSubmit()
}

func (s *askSession) advanceOrSubmit() (bool, AskResult, error) {
	if !s.multiTab {
		return true, s.buildResult(), nil
	}
	// Move to next unanswered question, or to Submit tab once every question is answered.
	for step := 1; step <= len(s.tabs); step++ {
		cand := (s.activeTab + step) % len(s.tabs)
		if !s.tabs[cand].answered() {
			s.activeTab = cand
			return false, AskResult{}, nil
		}
	}
	s.activeTab = len(s.tabs) // Submit tab
	return false, AskResult{}, nil
}

func (s *askSession) handleTypingEvent(ev inputEvent) (bool, AskResult, error) {
	tab := s.tabs[s.activeTab]
	switch ev.kind {
	case keyEscape:
		s.typing = false
		return false, AskResult{}, nil

	case keyEnter:
		if strings.TrimSpace(tab.custom.String()) == "" {
			s.notice = "there is no answer yet: type one, or press esc for the list"
			return false, AskResult{}, nil
		}
		s.typing = false
		if !tab.q.MultiSelect {
			clear(tab.chosen)
		}
		tab.useCustom = true
		return s.advanceOrSubmit()

	case keyText, keyPaste:
		if !tab.custom.insert(strings.NewReplacer("\r", " ", "\n", " ").Replace(ev.text)) {
			s.notice = fmt.Sprintf("an answer takes at most %d bytes; the rest was left out", maxFieldBytes)
		}

	default:
		tab.custom.edit(ev)
	}
	return false, AskResult{}, nil
}

func (s *askSession) buildResult() AskResult {
	answers := make([]AskAnswer, len(s.tabs))
	for i, tab := range s.tabs {
		answers[i] = tab.toAnswer()
	}
	return AskResult{Answers: answers}
}

func (s *askSession) cols() int {
	c, _, _ := s.editor.tty.Size()
	if c <= 0 {
		return defaultTermWidth
	}
	return max(c, minAskWidth)
}

// roomyRows is the least height at which a question and its answers have blank rows between
// them.
const roomyRows = 14

// minAskWidth is the width that the parts of a question need to be told apart.
const minAskWidth = 16

func (s *askSession) erase() { s.frame.erase() }

func (s *askSession) redraw() {
	cols := s.cols()
	_, termRows, _ := s.editor.tty.Size()
	styles := s.editor.styles

	head := []string{styles.Dim(strings.Repeat("─", max(10, cols-1))), s.renderTabBar(cols), ""}
	foot := []string{""}
	for _, row := range s.editor.messageRows(cols-3, s, styles) {
		foot = append(foot, "  "+row)
	}
	if len(foot) > 1 {
		foot = append(foot, "")
	}
	if s.notice != "" {
		for _, row := range styledRows(TermSafe(s.notice), max(20, cols-3), styles.Warn) {
			foot = append(foot, "  "+row)
		}
		foot = append(foot, "")
	}
	if !s.editor.writesMessage(s) { // the keys go to the message then
		for _, row := range s.footerHint(max(20, cols-3)) {
			foot = append(foot, styles.Dim("  "+row))
		}
	}

	// A frame taller than the terminal would lose its top line and could not be
	// redrawn. A short window has no room for blank rows.
	maxBody := 0
	if termRows > 0 {
		free := 1
		if termRows < roomyRows {
			free, head = 0, head[:2]
			foot = slices.DeleteFunc(foot, func(row string) bool { return row == "" })
		}
		maxBody = max(3, termRows-free-len(head)-len(foot))
	}
	var body []string
	if s.isSubmitTab() {
		body = s.renderSubmitBody(cols)
	} else {
		body = s.renderQuestionBody(cols, maxBody)
		if termRows > 0 && termRows < roomyRows { // an answer is worth more than the line above them
			if more := s.renderQuestionBody(cols, maxBody+1); len(more) > len(body) {
				head, body = head[1:], more
			}
		}
	}
	lines := append(append(head, body...), foot...)
	s.frame.draw(lines, cols)
}

func (s *askSession) renderTabBar(cols int) string {
	styles := s.editor.styles
	var parts []string
	parts = append(parts, "  "+styles.Bold("Ask"))

	renderTab := func(label string, active, answered bool) string {
		safe := oneLine(label)
		if answered {
			safe += " ✓"
		}
		if active {
			if styles.NoColor() {
				return "[" + safe + "]"
			}
			return sgrInverse + " " + safe + " " + sgrReset
		}
		if answered && !styles.NoColor() {
			return oneLine(label) + " " + styles.DiffAdd("✓")
		}
		return styles.Dim(safe)
	}

	// Clamp tab header width on narrow terminals so the tab bar never wraps.
	maxHdr := 18
	if n := s.totalTabs(); n > 0 {
		budget := (cols - 12 - n*4) / n
		maxHdr = max(6, min(18, budget))
	}
	for i, tab := range s.tabs {
		parts = append(parts, renderTab(ellipsize(oneLine(tab.header), maxHdr), i == s.activeTab, tab.answered()))
	}
	if s.multiTab {
		parts = append(parts, renderTab("Submit", s.isSubmitTab(), false))
	}
	sep := "   "
	if cols < 64 {
		sep = " "
	}
	bar := strings.Join(parts, sep)
	if visibleWidth(bar) < cols {
		return bar
	}
	// Only the open one has room, with its place among the others.
	at := fmt.Sprintf("%d/%d ", s.activeTab+1, s.totalTabs())
	name := "Submit"
	if !s.isSubmitTab() {
		name = s.tabs[s.activeTab].header
	}
	return parts[0] + " " + styles.Dim(at) + renderTab(ellipsize(oneLine(name), max(6, cols-14)), true, false)
}

// renderQuestionBody draws the question, its options and the custom-text row
// in at most maxRows rows (0: no limit). When they do not fit, descriptions
// shrink to one line each, then to the highlighted option's only, then go;
// after that the other options have one row each and scroll with the cursor, and
// a question longer than half of the rows is cut.
func (s *askSession) renderQuestionBody(cols, maxRows int) []string {
	styles := s.editor.styles
	tab := s.tabs[s.activeTab]
	wrapW := max(20, cols-4)
	question := strings.Split(WrapPlainWords(oneLine(tab.q.Question), wrapW), "\n")

	var opts []string
	from, to := 0, 0 // the rows of the highlighted option
	for detail := askWhole; detail <= askLeast; detail++ {
		opts = nil
		for i := range tab.q.Options {
			if i == tab.cursor {
				from = len(opts)
			}
			opts = append(opts, s.optionRows(i, cols, detail)...)
			if i == tab.cursor {
				to = len(opts)
			}
		}
		if tab.cursor == len(tab.q.Options) {
			from, to = len(opts), len(opts)+1
		}
		opts = append(opts, s.renderCustomRow(cols))
		if maxRows <= 0 || len(question)+len(opts) <= maxRows {
			return append(questionLines(question, styles), opts...)
		}
	}

	keepQ := min(len(question), max(1, (maxRows+1)/2, maxRows-len(opts)))
	if len(opts) > to-from { // that there are other answers is to be seen
		keepQ = max(1, min(keepQ, maxRows-(to-from)-1))
	}
	if keepQ < len(question) {
		question = append(question[:keepQ-1:keepQ-1], shorten(question[keepQ-1]+" "+question[keepQ], wrapW))
	}
	visible := min(len(opts), max(1, maxRows-len(question)))
	start := min(max(0, (from+to-visible)/2), len(opts)-visible, from)
	return append(questionLines(question, styles), opts[start:start+visible]...)
}

// How much of the options of a question is shown, from all to what a short window has
// room for.
const (
	askWhole  = iota // all of each
	askShort         // one row of each description
	askPicked        // the description of the highlighted option alone
	askLabels        // none
	askLeast         // one row for each option but the highlighted one
)

// optionRows draws option i, its label wrapped under itself, with as much of its description as
// detail says.
func (s *askSession) optionRows(i, cols, detail int) []string {
	styles := s.editor.styles
	tab := s.tabs[s.activeTab]
	opt, picked := tab.q.Options[i], i == tab.cursor
	num, box := fmt.Sprintf("%d. ", i+1), ""
	switch {
	case tab.q.MultiSelect && tab.chosen[i]:
		box = "[✓] "
	case tab.q.MultiSelect:
		box = "[ ] "
	case tab.chosen[i]:
		box = "✓ "
	}
	room := max(14, cols-5-len(num))
	rows := wrapWords(box+oneLine(opt.Label), room)
	if detail == askLeast && !picked && len(rows) > 1 {
		rows = []string{shorten(box+oneLine(opt.Label), room)}
	}
	for k, row := range rows {
		lead := num
		if k > 0 {
			lead = strings.Repeat(" ", len(num))
		}
		switch {
		case picked && k == 0:
			rows[k] = "  " + styles.Accent("❯ "+lead+row)
		case picked:
			rows[k] = "    " + styles.Accent(lead+row)
		default:
			rows[k] = "    " + styles.Dim(lead) + row
		}
	}
	desc := oneLine(opt.Description)
	if desc == "" || detail >= askLabels || detail == askPicked && !picked {
		return rows
	}
	descW := max(16, cols-9)
	if detail > askWhole {
		desc = shorten(desc, descW)
	}
	for row := range strings.SplitSeq(WrapPlainWords(desc, descW), "\n") {
		rows = append(rows, "       "+styles.Dim(row))
	}
	return rows
}

func questionLines(question []string, styles Styles) []string {
	lines := make([]string, len(question))
	for i, ql := range question {
		lines[i] = "  " + styles.Bold(ql)
	}
	return lines
}

// renderCustomRow draws the trailing "Type something else" row; while typing
// it is an input field with the caret at the edit position.
func (s *askSession) renderCustomRow(cols int) string {
	styles := s.editor.styles
	tab := s.tabs[s.activeTab]
	customIdx := len(tab.q.Options)
	customNum := fmt.Sprintf("%d.", customIdx+1)
	typed := oneLine(tab.custom.String())
	selected := tab.cursor == customIdx
	switch {
	case s.typing:
		prefix := "❯ " + customNum + " "
		w := cols - 1 - 2 - uniseg.StringWidth(prefix)
		if tab.custom.empty() {
			return "  " + styles.Accent(prefix) + caretField(tab.custom, w, styles) + styles.Dim(shorten(customOptionLabel, w-1))
		}
		return "  " + styles.Accent(prefix) + caretField(tab.custom, w, styles)
	case selected && typed != "":
		return "  " + styles.Accent("❯ "+customNum+" "+customOptionLabel+": "+typed)
	case selected:
		return "  " + styles.Accent("❯ "+customNum+" "+customOptionLabel)
	case typed != "" && tab.useCustom:
		return "    " + styles.Dim(customNum) + " ✓ " + typed
	default:
		return "    " + styles.Dim(customNum+" "+customOptionLabel)
	}
}

// caretCell draws the caret on cell, or after the text when that is empty.
func caretCell(cell string, styles Styles) string {
	if styles.NoColor() {
		return "_" + cell
	}
	if cell == "" {
		cell = " "
	}
	return sgrInverse + cell + sgrReset
}

// caretField draws an input field of at most w columns with its caret: the
// cluster under it in inverse video, or "_" without colors. Text
// wider than w shows the part around the caret, with "…" at each cut end.
func caretField(f textField, w int, styles Styles) string {
	clusters, cursor := f.clusters, f.cursor
	n := len(clusters)
	safe := make([]string, n)
	widths := make([]int, n)
	total := 0
	for i, cl := range clusters {
		safe[i] = oneLine(cl)
		if safe[i] == "" {
			safe[i] = " "
		}
		widths[i] = max(1, uniseg.StringWidth(safe[i]))
		total += widths[i]
	}
	// The caret takes a column of its own at the end of the text, and anywhere
	// without colors, where it is drawn as an extra "_".
	caretW := 0
	if cursor == n || styles.NoColor() {
		caretW = 1
	}
	lo, hi := 0, n
	if total+caretW > w {
		budget := w - 2 // room for "…" at both ends
		used := caretW
		lo, hi = cursor, cursor
		if cursor < n {
			used += widths[cursor]
			hi++
		}
		for lo > 0 && used+widths[lo-1] <= budget {
			lo--
			used += widths[lo]
		}
		for hi < n && used+widths[hi] <= budget {
			used += widths[hi]
			hi++
		}
	}
	var b strings.Builder
	if lo > 0 {
		b.WriteString("…")
	}
	for i := lo; i < hi; i++ {
		if i == cursor {
			b.WriteString(caretCell(safe[i], styles))
		} else {
			b.WriteString(safe[i])
		}
	}
	if cursor == n {
		b.WriteString(caretCell("", styles))
	}
	if hi < n {
		b.WriteString("…")
	}
	return b.String()
}

func (s *askSession) renderSubmitBody(cols int) []string {
	styles := s.editor.styles
	var lines []string
	lines = append(lines, "  "+styles.Bold("Review your answers:"))
	lines = append(lines, "")

	labelW := 12
	for _, tab := range s.tabs {
		labelW = max(labelW, min(22, uniseg.StringWidth(oneLine(tab.header))+2))
	}
	for _, tab := range s.tabs {
		hdr := oneLine(tab.header)
		pad := strings.Repeat(" ", max(1, labelW-uniseg.StringWidth(hdr)))
		ans := tab.answerSummary()
		if ans == "" {
			lines = append(lines, "  "+styles.Warn("! ")+hdr+pad+styles.Dim("(not answered yet)"))
		} else {
			avail := max(16, cols-labelW-8)
			lines = append(lines, "  "+styles.DiffAdd("✓ ")+styles.Bold(hdr)+pad+ellipsize(oneLine(ans), avail))
		}
	}
	return lines
}

// leftIsFree reports that ← neither moves the cursor in a text nor goes back to
// the question before.
func (s *askSession) leftIsFree() bool {
	if s.typing {
		return s.tabs[s.activeTab].custom.empty()
	}
	return s.activeTab == 0
}

// footerHint lists the keys that work now in at most two rows of width columns;
// "↑/↓ to navigate" is left out first when they do not fit.
func (s *askSession) footerHint(width int) []string {
	const nav = "↑/↓ to navigate"
	// What the footer says of the key that confirms and the one that cancels.
	const (
		enterConfirm = "enter to confirm"
		escCancel    = "esc to cancel"
	)
	hint := func(drop string, parts ...string) []string {
		if s.editor.canLeave() && s.leftIsFree() {
			parts = append(parts, "← to leave it for later")
		}
		return hintRows(width, 2, drop, parts...)
	}
	switch {
	case s.typing:
		return hint("", "type your answer", enterConfirm, "esc to go back")
	case s.isSubmitTab():
		return hint("", "enter to submit", "←/→ to edit", escCancel)
	case s.tabs[s.activeTab].q.MultiSelect && s.multiTab:
		return hint(nav, nav, "space to toggle", "←/→ to switch", enterConfirm, escCancel)
	case s.tabs[s.activeTab].q.MultiSelect:
		return hint(nav, nav, "space to toggle", enterConfirm, escCancel)
	case s.multiTab:
		return hint(nav, nav, "←/→ to switch", "enter to select", escCancel)
	default:
		return hint(nav, nav, "enter to select", escCancel)
	}
}

func (s *askSession) printFinalSummary(res AskResult) {
	styles := s.editor.styles
	var b strings.Builder
	for _, a := range res.Answers {
		b.WriteString("  " + styles.Dim(oneLine(a.Header)+": ") + oneLine(a.Text()) + "\r\n")
	}
	_, _ = io.WriteString(s.editor.out, b.String())
}
