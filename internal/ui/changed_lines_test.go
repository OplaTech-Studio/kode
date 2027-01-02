package ui

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// What an edit changed stands under it with the numbers that the lines have in the file:
// in auto mode nobody has seen it before.
func TestAnEditShowsWhatItChanged(t *testing.T) {
	t.Parallel()
	before, after := numbered(30), strings.Replace(strings.Replace(numbered(30), "line 3\n", "", 1), "line 20\n", "new\tone\nline 20\n", 1)
	many := numbered(60)
	for name, c := range map[string]struct {
		label, summary string
		changes        []FileDiff
		want           []string
	}{
		"two places": {"edit_file a.go", "+1 -1", []FileDiff{{Path: "a.go", OldContent: before, NewContent: after}}, []string{
			"⏺ Update(a.go)", "  ⎿  Updated a.go with 1 addition and 1 removal",
			"      1   line 1", "      2   line 2", "      3 - line 3", "      3   line 4", "      4   line 5", "      5   line 6",
			"        …",
			"     16   line 17", "     17   line 18", "     18   line 19", "     19 + new    one", "     20   line 20", "     21   line 21", "     22   line 22",
		}},
		"a new file": {"write_file b.txt", "+60", []FileDiff{{Path: "b.txt", NewContent: many}}, []string{
			"⏺ Write(b.txt)", "  ⎿  Wrote 60 lines to b.txt",
			"      1 + line 1", "      2 + line 2", "      3 + line 3", "      4 + line 4", "      5 + line 5",
			"      6 + line 6", "      7 + line 7", "      8 + line 8", "      9 + line 9", "     10 + line 10",
			"     … 50 more lines (ctrl+o to show)",
		}},
		"several files": {"lsp_edit rename", "2 files updated", []FileDiff{{Path: "a.go", OldContent: "f\n", NewContent: "g\n"}, {Path: "b\x1b.go", OldContent: "\x00", NewContent: "\x00\x00"}}, []string{
			"⏺ lsp_edit rename", "  ⎿  2 files updated", "     a.go", "     1 - f", "     1 + g", `     b\x1b.go`, "       binary file, 1 byte, 2 after",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			a := NewActivity(NewRenderer(&out, NewStyles(true)), false, nil)
			call := ToolCall{Agent: "main", Label: c.label, Step: 1, Count: 1}
			a.Start(call)
			call.Changes = c.changes
			a.Done(call, c.summary, false)
			got := strings.Split(strings.TrimSpace(screenText(out.String())), "\n")
			for i := 1; i < max(len(got), len(c.want)); i++ {
				if i >= len(got) || i >= len(c.want) || got[i] != c.want[i] {
					t.Fatalf("row %d of:\n%s\nwant:\n%s", i, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
				}
			}
		})
	}
}

// A minified file is one line of a megabyte: the conversation has the place that is another,
// and not 2000 rows of it.
func TestAnEditInAVeryLongLineShowsThePlace(t *testing.T) {
	t.Parallel()
	line := func(middle string) string {
		return strings.Repeat("ế", 100_000) + middle + strings.Repeat("y", 100_000)
	}
	for name, c := range map[string]struct {
		was, is    string
		has, hasNo []string
	}{
		"one line":                   {line("var b=2;"), line("var b=3;"), []string{"- … ế", "var b=2;y", "+ … ế", "var b=3;y", "the rest of the long lines (ctrl+o to show)"}, []string{"\ufffd"}},
		"two lines":                  {line("one") + "\n" + line("two"), line("1st") + "\n" + line("2nd"), []string{"one", "two", "1st", "2nd"}, nil},
		"a neighbour that is long":   {"a\n" + line("same"), "b\n" + line("same"), []string{"1 - a", "1 + b", "2   ế"}, []string{"same"}},
		"a long line that is new":    {"a\n", "a\n" + line("zwei"), []string{"2 + ế"}, []string{"zwei"}},
		"a short line that got long": {"y\n", line(""), []string{"1 - y", "1 + ế"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			a := NewActivity(NewRenderer(&out, NewStyles(true)), false, nil)
			a.Done(ToolCall{Agent: "main", Label: "edit_file min.js", Step: 1, Count: 1, Changes: []FileDiff{{Path: "min.js", OldContent: c.was, NewContent: c.is}}}, "+1 -1", false)
			got := screenText(out.String())
			if rows := strings.Count(got, "\n"); rows > 60 {
				t.Errorf("%d rows", rows)
			}
			joined := strings.ReplaceAll(strings.ReplaceAll(got, "\n", ""), strings.Repeat(" ", 9)+lineGoesOn, "")
			for _, want := range c.has {
				if !strings.Contains(joined, want) {
					t.Errorf("no %q in\n%s", want, got)
				}
			}
			for _, bad := range c.hasNo {
				if strings.Contains(joined, bad) {
					t.Errorf("%q in\n%s", bad, got)
				}
			}
			if len(a.thoughts) != 1 || len(a.thoughts[0].text) < 400_000 {
				t.Errorf("ctrl+o does not have all of it")
			}
		})
	}
}

// ctrl+o has the lines that the conversation leaves out.
func TestCtrlOHasTheWholeChange(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(&bytes.Buffer{}, NewStyles(true)), false, nil)
	a.Done(ToolCall{Agent: "main", Label: "write_file b.txt", Step: 1, Count: 1, Changes: []FileDiff{{Path: "b.txt", NewContent: numbered(60)}}}, "+60", false)
	if len(a.thoughts) != 1 || !strings.Contains(a.thoughts[0].text, "\n60 + line 60\n") {
		t.Fatalf("kept: %q", a.thoughts)
	}
}

func TestAColumnStandsWhereTheTableSays(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	md := newMarkdownStream(&out, NewStyles(true), func() int { return 80 }, nil, nil)
	if err := md.Write("| name | tokens | ok |\n|:---|---:|:-:|\n| a | 1 | y |\n| b | 12345 | n |\n"); err != nil {
		t.Fatal(err)
	}
	if err := md.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"│ name │ tokens │ ok  │", "│ a    │      1 │  y  │", "│ b    │  12345 │  n  │"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

// The numbers beside a diff are those of the file, so that a line can be found there.
func TestTheNumbersOfADiffAreThoseOfTheFile(t *testing.T) {
	t.Parallel()
	_, _, units := layoutDiff(NewStyles(true), "a.go · +1 -1\n@@ -10,3 +20,3 @@ func f() {\n one\n-two\n+TWO\n three\n\\ No newline at end of file\n\nb.go · new file\n@@ -0,0 +1 @@\n+x\n", 80)
	var got []int
	for _, u := range units {
		got = append(got, u.num)
	}
	if want := "[0 0 20 11 21 22 0 0 0 0 1]"; fmt.Sprint(got) != want {
		t.Errorf("numbers %v, want %s", got, want)
	}
}

func TestAKeyStandsOutFromWhatItDoes(t *testing.T) {
	t.Parallel()
	st := NewStyles(false)
	for row, want := range map[string]string{
		"  ctrl+j, or \\ then enter  new line": "  ctrl+j, or \\ then enter" + st.Dim("  new line"),
		"            goes on":                  st.Dim("            goes on"),
		"  … 3 more":                           st.Dim("  … 3 more"),
	} {
		if got := keyRow(row, st); got != want {
			t.Errorf("%q: %q, want %q", row, got, want)
		}
	}
}
