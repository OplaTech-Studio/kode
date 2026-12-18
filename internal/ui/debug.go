package ui

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxPinnedDebugRows caps the fullscreen pinned debugger block height (header + locals).
	maxPinnedDebugRows = 6
)

// DebugVar represents one bounded, untrusted local variable in a paused frame.
type DebugVar struct {
	Name  string
	Type  string
	Value string
}

// DebugPauseState describes the active debugger stop location and top-frame
// locals shown in the pinned fullscreen block and classic pause summary.
type DebugPauseState struct {
	Paused        bool
	Reason        string
	Location      string
	Function      string
	Locals        []DebugVar
	OmittedLocals int
}

func cloneDebugPauseState(st DebugPauseState) DebugPauseState {
	st.Locals = slices.Clone(st.Locals)
	return st
}

func equalDebugPauseState(a, b DebugPauseState) bool {
	return a.Paused == b.Paused &&
		a.Reason == b.Reason &&
		a.Location == b.Location &&
		a.Function == b.Function &&
		a.OmittedLocals == b.OmittedLocals &&
		slices.Equal(a.Locals, b.Locals)
}

func sanitizeDebugLine(s string) string {
	flat := strings.NewReplacer("\r\n", "⏎", "\n", "⏎", "\r", "⏎", "\t", " ").Replace(strings.TrimSpace(s))
	return TermSafe(flat)
}

func debugHeaderLabel(st DebugPauseState) string {
	reason := sanitizeDebugLine(st.Reason)
	loc := sanitizeDebugLine(st.Location)
	fn := sanitizeDebugLine(st.Function)

	label := "Paused"
	if loc != "" {
		label += " · " + loc
	}
	if fn != "" {
		label += " · " + fn
	}
	if reason != "" {
		label += " (" + reason + ")"
	}
	return label
}

func debugVarRow(v DebugVar, styles Styles, width int) string {
	const indent = "    "
	name := sanitizeDebugLine(v.Name)
	if name == "" {
		name = "_"
	}
	val := sanitizeDebugLine(v.Value)
	typ := sanitizeDebugLine(v.Type)

	var line string
	if typ != "" {
		line = name + " (" + typ + ") = " + val
	} else {
		line = name + " = " + val
	}
	fitted := ellipsize(line, max(8, width-len(indent)))
	return indent + styles.Plain(fitted)
}

// FormatDebugPause renders a paused debugger block for the classic renderer,
// sanitizing every adapter/target field through TermSafe and bounding width.
func FormatDebugPause(st DebugPauseState, styles Styles, width int) string {
	if !st.Paused {
		return ""
	}
	if width <= 0 {
		width = defaultTermWidth - 1
	}
	var b strings.Builder
	head := ellipsize(debugHeaderLabel(st), max(8, width-4))
	b.WriteString("  " + styles.Warn("■") + " " + styles.Bold(head) + "\n")
	if len(st.Locals) == 0 {
		b.WriteString("    " + styles.Dim("(no locals)") + "\n")
		return b.String()
	}
	for _, v := range st.Locals {
		b.WriteString(debugVarRow(v, styles, width) + "\n")
	}
	if st.OmittedLocals > 0 {
		more := fmt.Sprintf("… +%d more locals", st.OmittedLocals)
		b.WriteString("    " + styles.Dim(ellipsize(more, max(4, width-4))) + "\n")
	}
	return b.String()
}

// PinnedDebugRows lays out the compact fullscreen paused-debugger block pinned
// above the input box, bounded to maxRows rows and cols-1 columns.
func PinnedDebugRows(st DebugPauseState, styles Styles, cols, maxRows int) []string {
	if !st.Paused || maxRows < 2 {
		return nil
	}
	if cols < 20 {
		cols = defaultTermWidth
	}
	width := cols - 1
	headLabel := debugHeaderLabel(st)
	headText := fitHint(max(6, width-4), "/debug stop", headLabel, "/debug stop")

	out := make([]string, 0, min(maxRows, max(2, len(st.Locals)+1)))
	out = append(out, "  "+styles.Warn("■")+" "+styles.Dim(headText))

	slots := maxRows - 1
	if len(st.Locals) == 0 {
		out = append(out, "    "+styles.Dim(ellipsize("(no locals)", max(4, width-4))))
		return out
	}

	totalLocals := len(st.Locals) + max(0, st.OmittedLocals)
	if len(st.Locals) <= slots && st.OmittedLocals <= 0 {
		for _, v := range st.Locals {
			out = append(out, debugVarRow(v, styles, width))
		}
		return out
	}

	if slots == 1 {
		out = append(out, debugVarRow(st.Locals[0], styles, width))
		return out
	}

	show := min(len(st.Locals), slots-1)
	for _, v := range st.Locals[:show] {
		out = append(out, debugVarRow(v, styles, width))
	}
	hidden := max(0, totalLocals-show)
	if hidden > 0 {
		more := "… +" + strconv.Itoa(hidden) + " more locals"
		out = append(out, "    "+styles.Dim(ellipsize(more, max(4, width-4))))
	}
	return out
}

// DebugPause prints a paused debugger block to the classic conversation stream.
func (r *Renderer) DebugPause(st DebugPauseState) {
	text := FormatDebugPause(st, r.styles, r.cols()-1)
	if text == "" {
		return
	}
	markBlock(r.rows.w, true)
	_, _ = io.WriteString(r.out, text)
}
