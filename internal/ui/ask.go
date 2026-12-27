package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/rivo/uniseg"
)

const (
	sgrInverse        = "\x1b[7m"
	customOptionLabel = "Type something else"
	maxAskCustomBytes = 4096
)

// AskOption is one selectable choice inside an AskQuestion.
type AskOption struct {
	Label       string
	Description string
}

// AskQuestion represents one question tab inside an interactive AskPrompt.
type AskQuestion struct {
	Header      string
	Question    string
	Options     []AskOption
	MultiSelect bool
}

// AskPrompt configures an interactive multi-tab question dialog (Claude Code style).
type AskPrompt struct {
	Questions []AskQuestion
}

// AskAnswer captures the user's selected option(s) or custom typed text for one question.
type AskAnswer struct {
	Header   string
	Question string
	Selected []string
	Custom   string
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

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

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
	q              AskQuestion
	header         string
	cursor         int          // 0..len(Options) where len(Options) is "Type something else"
	chosen         map[int]bool // selected option indices (len 1 for single-select, >=0 for multi-select)
	customClusters []string     // typed text when "Type something else" is active/filled
	customCursor   int
	useCustom      bool
}

func (s *askTabState) answered() bool {
	if s.useCustom && strings.TrimSpace(strings.Join(s.customClusters, "")) != "" {
		return true
	}
	return len(s.chosen) > 0
}

func (s *askTabState) answerSummary() string {
	if s.useCustom {
		if txt := strings.TrimSpace(strings.Join(s.customClusters, "")); txt != "" {
			return txt
		}
	}
	var labels []string
	for i, opt := range s.q.Options {
		if s.chosen[i] {
			labels = append(labels, opt.Label)
		}
	}
	return strings.Join(labels, ", ")
}

func (s *askTabState) toAnswer() AskAnswer {
	ans := AskAnswer{
		Header:   s.header,
		Question: s.q.Question,
	}
	if s.useCustom {
		if txt := strings.TrimSpace(strings.Join(s.customClusters, "")); txt != "" {
			ans.Custom = txt
			return ans
		}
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
	frame     inlineFrame
}

func (e *Editor) runAskSession(ctx context.Context, req AskPrompt) (AskResult, error) {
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
	s.redraw()
	e.dialogShownLocked()
	e.waitForQuiet(true)

	for {
		if err := ctx.Err(); err != nil {
			s.erase()
			return AskResult{Cancelled: true}, err
		}

		ev, readErr := e.readAnswer(e.readInputEvent, s.leftIsFree, func(int) { /* keys typed too early are not counted here */ })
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
	s.notice = ""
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
		if s.isSubmitTab() || !s.tabs[s.activeTab].q.MultiSelect || strings.Trim(ev.text, "123456789 ") != "" {
			return s.handleNavigationText(ev.text)
		}
		for _, key := range ev.text {
			if done, res, err := s.handleNavigationText(string(key)); done || s.typing {
				return done, res, err
			}
		}
		return false, AskResult{}, nil

	case keyPaste:
		s.editor.pastedIntoBox(ev.text)

	case keyEnter:
		return s.handleEnter()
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
			tab.useCustom = false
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
				tab.useCustom = false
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
			tab.useCustom = false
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
		s.typing = false
		typed := strings.TrimSpace(strings.Join(tab.customClusters, ""))
		if typed == "" {
			return false, AskResult{}, nil
		}
		clear(tab.chosen)
		tab.useCustom = true
		return s.advanceOrSubmit()

	case keyBackspace:
		if tab.customCursor > 0 {
			tab.customClusters = append(tab.customClusters[:tab.customCursor-1], tab.customClusters[tab.customCursor:]...)
			tab.customCursor--
		}
		return false, AskResult{}, nil

	case keyDelete:
		if tab.customCursor < len(tab.customClusters) {
			tab.customClusters = append(tab.customClusters[:tab.customCursor], tab.customClusters[tab.customCursor+1:]...)
		}
		return false, AskResult{}, nil

	case keyLeft:
		if tab.customCursor > 0 {
			tab.customCursor--
		}
		return false, AskResult{}, nil

	case keyRight:
		if tab.customCursor < len(tab.customClusters) {
			tab.customCursor++
		}
		return false, AskResult{}, nil

	case keyHome:
		tab.customCursor = 0
		return false, AskResult{}, nil

	case keyEnd:
		tab.customCursor = len(tab.customClusters)
		return false, AskResult{}, nil

	case keyCtrlU:
		tab.customClusters = tab.customClusters[tab.customCursor:]
		tab.customCursor = 0
		return false, AskResult{}, nil

	case keyText, keyPaste:
		clean := strings.ReplaceAll(strings.ReplaceAll(ev.text, "\r", " "), "\n", " ")
		if clean == "" {
			return false, AskResult{}, nil
		}
		curLen := len(strings.Join(tab.customClusters, ""))
		if fits := cutGraphemes(clean, max(0, maxAskCustomBytes-curLen)); fits != clean {
			clean = fits
			s.notice = fmt.Sprintf("an answer takes at most %d bytes; the rest was left out", maxAskCustomBytes)
		}
		before := strings.Join(tab.customClusters[:tab.customCursor], "")
		after := strings.Join(tab.customClusters[tab.customCursor:], "")
		beforeIns := splitGraphemes(before + clean)
		all := splitGraphemes(before + clean + after)
		tab.customClusters = all
		tab.customCursor = min(len(beforeIns), len(all))
		return false, AskResult{}, nil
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

// minAskWidth is the width that the parts of a question need to be told apart.
const minAskWidth = 16

func (s *askSession) erase() { s.frame.erase() }

func (s *askSession) redraw() {
	cols := s.cols()
	_, termRows, _ := s.editor.tty.Size()
	styles := s.editor.styles

	head := []string{
		styles.Dim(strings.Repeat("─", max(10, cols-1))),
		s.renderTabBar(cols),
		"",
	}
	var foot []string
	if s.notice != "" {
		foot = append(foot, "", "  "+styles.Warn(s.notice))
	}
	foot = append(foot, "", styles.Dim("  "+s.footerHint(max(20, cols-3))))

	// The frame keeps one row free under the terminal height, so its top line
	// never scrolls away and the redraw can still reach it.
	maxBody := 0
	if termRows > 0 {
		maxBody = max(3, termRows-1-len(head)-len(foot))
	}
	var body []string
	if s.isSubmitTab() {
		body = s.renderSubmitBody(cols)
	} else {
		body = s.renderQuestionBody(cols, maxBody)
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
	return strings.Join(parts, sep)
}

// renderQuestionBody draws the question, its options and the custom-text row
// in at most maxRows rows (0: no limit). When they do not fit, descriptions
// shrink to one line each, then to the highlighted option's only, then go;
// after that the question is cut and the option rows scroll with the cursor.
func (s *askSession) renderQuestionBody(cols, maxRows int) []string {
	styles := s.editor.styles
	tab := s.tabs[s.activeTab]
	wrapW := max(20, cols-4)

	question := strings.Split(WrapPlainWords(oneLine(tab.q.Question), wrapW), "\n")

	descW := max(16, cols-9)
	labels := make([]string, len(tab.q.Options))
	descs := make([][]string, len(tab.q.Options))
	for i, opt := range tab.q.Options {
		num := fmt.Sprintf("%d.", i+1)
		box := ""
		if tab.q.MultiSelect {
			if tab.chosen[i] {
				box = "[✓] "
			} else {
				box = "[ ] "
			}
		} else if tab.chosen[i] {
			box = "✓ "
		}
		if i == tab.cursor {
			labels[i] = "  " + styles.Accent("› "+ellipsize(num+" "+box+oneLine(opt.Label), max(16, cols-5)))
		} else {
			labels[i] = "    " + styles.Dim(num) + " " + ellipsize(box+oneLine(opt.Label), max(14, cols-8))
		}
		if desc := oneLine(opt.Description); desc != "" {
			descs[i] = strings.Split(WrapPlainWords(desc, descW), "\n")
		}
	}

	// optionRows lays out every option row, with descriptions in the given
	// mode: 0 whole, 1 one line each, 2 the highlighted option's line, 3 none.
	optionRows := func(mode int) []string {
		var rows []string
		for i, label := range labels {
			rows = append(rows, label)
			d := descs[i]
			switch {
			case len(d) == 0 || mode == 3 || mode == 2 && i != tab.cursor:
				continue
			case mode > 0 && len(d) > 1:
				d = []string{truncateCells(d[0], descW-1) + "…"}
			}
			for _, dl := range d {
				rows = append(rows, "       "+styles.Dim(dl))
			}
		}
		return append(rows, s.renderCustomRow(cols))
	}

	var opts []string
	for mode := range 4 {
		opts = optionRows(mode)
		if maxRows <= 0 || len(question)+len(opts) <= maxRows {
			return append(questionLines(question, styles), opts...)
		}
	}

	// Still too tall: keep at least one question row, then scroll the options
	// (one row each now) so the highlighted one stays in view.
	keepQ := max(1, min(len(question), maxRows-len(opts)))
	if keepQ < len(question) {
		question = append(question[:keepQ-1:keepQ-1], truncateCells(question[keepQ-1], wrapW-1)+"…")
	}
	visible := max(1, maxRows-len(question))
	if visible < len(opts) {
		start := min(max(0, tab.cursor-visible/2), len(opts)-visible)
		opts = opts[start : start+visible]
	}
	return append(questionLines(question, styles), opts...)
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
	typed := oneLine(strings.Join(tab.customClusters, ""))
	selected := tab.cursor == customIdx
	switch {
	case s.typing:
		prefix := "› " + customNum + " "
		w := cols - 1 - 2 - uniseg.StringWidth(prefix)
		return "  " + styles.Accent(prefix) + caretField(tab.customClusters, tab.customCursor, w, styles)
	case selected && typed != "":
		return "  " + styles.Accent("› "+customNum+" "+customOptionLabel+": "+typed)
	case selected:
		return "  " + styles.Accent("› "+customNum+" "+customOptionLabel)
	case typed != "" && tab.useCustom:
		return "    " + styles.Dim(customNum) + " ✓ " + typed
	default:
		return "    " + styles.Dim(customNum+" "+customOptionLabel)
	}
}

// caretField draws an input field of at most w columns with the caret at
// cursor: the cluster under it in inverse video, or "_" without colors. Text
// wider than w shows the part around the caret, with "…" at each cut end.
func caretField(clusters []string, cursor, w int, styles Styles) string {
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
	caret := func(cell string) string {
		if styles.NoColor() {
			return "_" + cell
		}
		if cell == "" {
			cell = " "
		}
		return sgrInverse + cell + sgrReset
	}
	var b strings.Builder
	if lo > 0 {
		b.WriteString("…")
	}
	for i := lo; i < hi; i++ {
		if i == cursor {
			b.WriteString(caret(safe[i]))
		} else {
			b.WriteString(safe[i])
		}
	}
	if cursor == n {
		b.WriteString(caret(""))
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
		return len(s.tabs[s.activeTab].customClusters) == 0
	}
	return s.activeTab == 0
}

// footerHint lists the keys that work now within width; "↑/↓ to navigate"
// is left out first when they do not fit.
func (s *askSession) footerHint(width int) string {
	const nav = "↑/↓ to navigate"
	// What the footer says of the key that confirms and the one that cancels.
	const (
		enterConfirm = "enter to confirm"
		escCancel    = "esc to cancel"
	)
	hint := func(drop string, parts ...string) string {
		if s.editor.canLeave() && s.leftIsFree() {
			parts = append(parts, "← to leave it open")
		}
		return fitHint(width, drop, parts...)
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
		val := a.Custom
		if val == "" {
			val = strings.Join(a.Selected, ", ")
		}
		b.WriteString("  " + styles.Dim(oneLine(a.Header)+": ") + oneLine(val) + "\r\n")
	}
	_, _ = io.WriteString(s.editor.out, b.String())
}
