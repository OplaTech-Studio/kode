package ui

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestDebugPauseSanitizesHostileSequencesAndBoundsRows(t *testing.T) {
	t.Parallel()

	locals := make([]DebugVar, 12)
	for i := range locals {
		locals[i] = DebugVar{
			Name:  "v" + strconv.Itoa(i) + "\x1b[31m",
			Type:  "string\u202e",
			Value: "payload \x1b]52;c;cHdu\x07 \x1b]8;;https://evil.invalid\x1b\\link\x1b]8;;\x1b\\ \r\n" + strings.Repeat("x", 120),
		}
	}
	st := DebugPauseState{
		Paused:        true,
		Reason:        "breakpoint\x1b[2J",
		Location:      "cmd/app/main.go:42\u202e",
		Function:      "main.run\r\nFAKE",
		Locals:        locals,
		OmittedLocals: 5,
	}

	classic := FormatDebugPause(st, NewStyles(true), 72)
	if strings.ContainsAny(classic, "\x1b\x07\r\u202e\u202c\u2066\u2069") {
		t.Fatalf("classic FormatDebugPause leaked raw escape or bidi sequence: %q", classic)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(classic, "\n"), "\n") {
		if w := uniseg.StringWidth(line); w > 72 {
			t.Errorf("classic line wider than 72 cols (%d): %q", w, line)
		}
	}

	colored := FormatDebugPause(st, NewStyles(false), 72)
	if strings.Contains(colored, "\x1b]52;") || strings.Contains(colored, "\x1b]8;;") ||
		strings.ContainsAny(colored, "\x07\r\u202e\u202c\u2066\u2069") {
		t.Fatalf("colored FormatDebugPause leaked hostile OSC or bidi sequence: %q", colored)
	}

	pinned := PinnedDebugRows(st, NewStyles(true), 60, maxPinnedDebugRows)
	if len(pinned) != maxPinnedDebugRows {
		t.Fatalf("pinned rows = %d, want %d:\n%s", len(pinned), maxPinnedDebugRows, strings.Join(pinned, "\n"))
	}
	joined := strings.Join(pinned, "\n")
	if !strings.Contains(joined, "cmd/app/main.go:42") || !strings.Contains(joined, "more locals") {
		t.Errorf("pinned rows missing location or omitted summary:\n%s", joined)
	}
	for _, row := range pinned {
		if strings.ContainsAny(row, "\x1b\x07\r\n\u202e\u202c\u2066\u2069") {
			t.Fatalf("pinned row leaked raw escape/newline/bidi: %q", row)
		}
		if w := uniseg.StringWidth(row); w > 59 {
			t.Errorf("pinned row width %d > 59: %q", w, row)
		}
	}

	if cleared := PinnedDebugRows(DebugPauseState{Paused: false, Location: "main.go:1"}, NewStyles(true), 60, 6); cleared != nil {
		t.Fatalf("expected nil rows when Paused=false, got %v", cleared)
	}
}

func TestActivitySetDebugPauseClassicAndFullscreenClear(t *testing.T) {
	t.Parallel()

	var classicBuf bytes.Buffer
	r := NewRenderer(&classicBuf, NewStyles(true))
	r.SetInteractive(func() int { return 70 })
	act := NewActivity(r, false, func() int { return 70 })

	paused := DebugPauseState{
		Paused:   true,
		Reason:   "breakpoint",
		Location: "main.go:18",
		Function: "main.compute",
		Locals:   []DebugVar{{Name: "count", Type: "int", Value: "42\x1b]52;c;ZXZpbA==\x07\u202e"}},
	}
	act.SetDebugPause(paused)
	got := classicBuf.String()
	if !strings.Contains(got, "main.go:18") || !strings.Contains(got, "count (int) = 42") {
		t.Fatalf("classic pause output missing stop info:\n%s", got)
	}
	if strings.ContainsAny(got, "\x07\u202e") || strings.Contains(got, "\x1b]52;") {
		t.Fatalf("classic pause output leaked hostile escape/bidi:\n%s", got)
	}

	// Clearing when running or stopped emits nothing extra in classic mode.
	classicBuf.Reset()
	act.SetDebugPause(DebugPauseState{})
	if classicBuf.Len() != 0 {
		t.Fatalf("expected no extra classic output when clearing pause, got %q", classicBuf.String())
	}

	rig := newFullscreenRig(t, 70, 18)
	writeLines(rig.scr, 1, 3)
	rig.waitScreen(t, "the box", shows("────"))

	fsAct := NewActivity(NewRenderer(rig.scr, NewStyles(true)), false, func() int { return 70 })
	NewPrompter(PrompterOptions{Editor: rig.ed, Out: rig.scr, Styles: NewStyles(true), Activity: fsAct})

	fsAct.SetDebugPause(paused)
	rows := rig.waitScreen(t, "pinned debugger pause block above input box", shows("main.go:18"))
	joined := strings.Join(rows, "\n")
	if strings.ContainsAny(joined, "\x07\u202e") || strings.Contains(joined, "\x1b]52;") {
		t.Fatalf("fullscreen pinned debug rows leaked escape/bidi:\n%s", joined)
	}
	dbgIdx := 0
	boxIdx := 0
	for i, row := range rows {
		if strings.Contains(row, "main.go:18") {
			dbgIdx = i
		}
		if strings.HasPrefix(row, "────") && boxIdx == 0 {
			boxIdx = i
		}
	}
	if dbgIdx <= 0 || boxIdx <= dbgIdx {
		t.Fatalf("expected pinned debug block directly above input box (dbg=%d, box=%d):\n%s", dbgIdx, boxIdx, joined)
	}

	fsAct.SetDebugPause(DebugPauseState{})
	rig.waitScreen(t, "clearing pause unpins debugger block", func(cur []string) bool {
		return !strings.Contains(strings.Join(cur, "\n"), "main.go:18")
	})
}

func TestDebugToolDisplayNames(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"debug_start":    "DebugStart",
		"debug_attach":   "DebugAttach",
		"debug_break":    "DebugBreak",
		"debug_continue": "DebugContinue",
		"debug_step":     "DebugStep",
		"debug_stack":    "DebugStack",
		"debug_eval":     "DebugEval",
		"debug_stop":     "DebugStop",
	}
	for raw, want := range cases {
		if got := toolDisplayName(raw); got != want {
			t.Errorf("toolDisplayName(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPrompterDebugDialogsRefuseWhenNonInteractive(t *testing.T) {
	t.Parallel()

	p := NewPrompter(PrompterOptions{
		In:             strings.NewReader("y\n"),
		Out:            &bytes.Buffer{},
		Styles:         NewStyles(true),
		NonInteractive: true,
	})
	if res, err := p.ApproveDebug(context.Background(), DebugTrustPrompt{
		Adapter: "dlv", Binary: "/usr/local/bin/dlv", WorktreeRoot: "/repo",
	}); err != nil || res.Approved {
		t.Fatalf("ApproveDebug nonInteractive = (%+v, %v), want a no", res, err)
	}
	if res, err := p.ApproveDebugStart(context.Background(), DebugStartPrompt{
		Mode: "debug", Target: ".", Binary: "/usr/local/bin/dlv",
	}); err != nil || res.Approved {
		t.Fatalf("ApproveDebugStart nonInteractive = (%+v, %v), want unapproved", res, err)
	}
	if res, err := p.ApproveDebugEval(context.Background(), DebugEvalPrompt{
		Expression: "call sideEffect()",
	}); err != nil || res.Approved {
		t.Fatalf("ApproveDebugEval nonInteractive = (%+v, %v), want unapproved", res, err)
	}
}
