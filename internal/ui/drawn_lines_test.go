package ui_test

import (
	"strings"
	"testing"
)

// A model draws bars without a code block too, and every blank counts there: without them
// the bar of Q4 stands over Q1.
func TestAChartOutsideACodeBlockKeepsItsPlaces(t *testing.T) {
	t.Parallel()
	const chart = `         ██
   ▄▄    ██
██ ██ ██ ██
Q1 Q2 Q3 Q4

  0.8 ┤   ●
      └──────
       Jan   Feb`
	const prose = "**Tiến độ**: ████░░ 60%  \nand the *rest* of it, ─ as said ─\n- a bullet\n  that goes on\n   three blanks before a word"
	for _, size := range []int{1, 7, 0} {
		got := renderMD("Here it is:\n\n"+chart+"\n\n"+prose+"\n", true, 60, size)
		if want := "  " + strings.ReplaceAll(strings.ReplaceAll(chart, "\n", "\n  "), "\n  \n", "\n\n"); !strings.Contains(got, want+"\n") {
			t.Errorf("in pieces of %d bytes the chart is\n%s\nwant\n%s", size, got, want)
		}
		if !strings.Contains(got, "  Tiến độ: ████░░ 60%\n") || !strings.Contains(got, "  and the rest of it, ─ as said ─\n") || !strings.Contains(got, "\n  three blanks before a word") {
			t.Errorf("the text below it is\n%s", got)
		}
	}
}
