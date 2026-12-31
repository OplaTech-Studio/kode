package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// memoryDialog is the dialog a task sub-agent's command outside the
// workspace opens.
func memoryDialog(styles Styles) *approvalDialog {
	p := &Prompter{styles: styles}
	req := ShellPrompt{
		AgentName: "task-1", IsSubagent: true,
		Command:         "free -m; grep -E 'MemTotal|MemAvailable|SwapTotal' /proc/meminfo; ps -eo pid,rss,etime,comm,args --sort=-rss | head -16 | cut -c1-220",
		Reason:          "reads /proc/meminfo outside the workspace",
		PersistPrefixes: []string{"free", "grep"}, CanPersistPrefix: true,
	}
	return &approvalDialog{
		title:    dialogTitle(req.AgentName, "Bash command"),
		body:     indented(func(w int) []string { return commandRows(req.Command, w, styles) }),
		maxBody:  maxCommandRows,
		notes:    askingBecause(req.Reason),
		question: "Do you want to proceed?",
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			{label: "Yes, and don't ask again for " + p.shellGrantScope(req), choice: ChoicePersist},
			refuseOption,
		},
	}
}

func TestAQuestionSaysWhyTheJudgeLeftIt(t *testing.T) {
	t.Parallel()
	got := askingBecause("x", ApprovalResult{Feedback: "the second model did not answer: no connection"})
	if want := "You decide, as the second model did not answer: no connection"; len(got) != 2 || got[1] != want {
		t.Errorf("the notes are %q", got)
	}
	if got := askingBecause("x", ApprovalResult{}); len(got) != 1 {
		t.Errorf("without a judge the notes are %q", got)
	}
}

func TestApprovalDialogLayout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		cols int
		st   dialogState
		want []string
	}{
		{"80 columns", 80, dialogState{}, []string{
			"+-----------------------------------------------------------------------------+",
			"| task-1 · Bash command                                                       |",
			"|                                                                             |",
			"|   free -m; grep -E 'MemTotal|MemAvailable|SwapTotal' /proc/meminfo; ps      |",
			"|     -eo pid,rss,etime,comm,args --sort=-rss | head -16 | cut -c1-220        |",
			"|                                                                             |",
			"| Asking because: reads /proc/meminfo outside the workspace                   |",
			"|                                                                             |",
			"| Do you want to proceed?                                                     |",
			"| > 1. Yes                                                                    |",
			"|   2. Yes, and don't ask again for `free`, `grep` commands in this project   |",
			"|   3. No, and tell kode what to do differently (esc)                         |",
			"+-----------------------------------------------------------------------------+",
		}},
		{"50 columns", 50, dialogState{cursor: 2}, []string{
			"+-----------------------------------------------+",
			"| task-1 · Bash command                         |",
			"|                                               |",
			"|   free -m; grep -E                            |",
			"|     'MemTotal|MemAvailable|SwapTotal'         |",
			"|     /proc/meminfo; ps -eo                     |",
			"|     pid,rss,etime,comm,args --sort=-rss |     |",
			"|     head -16 | cut -c1-220                    |",
			"|                                               |",
			"| Asking because: reads /proc/meminfo outside   |",
			"| the workspace                                 |",
			"|                                               |",
			"| Do you want to proceed?                       |",
			"|   1. Yes                                      |",
			"|   2. Yes, and don't ask again for `free`,     |",
			"|      `grep` commands in this project          |",
			"| > 3. No, and tell kode what to do differently |",
			"|      (esc)                                    |",
			"+-----------------------------------------------+",
		}},
		{"the note input", 50, dialogState{typing: true, note: textField{splitGraphemes("use vm_stat"), 11}, early: 2}, []string{
			"+-----------------------------------------------+",
			"| task-1 · Bash command                         |",
			"|                                               |",
			"|   free -m; grep -E                            |",
			"|     'MemTotal|MemAvailable|SwapTotal'         |",
			"|     /proc/meminfo; ps -eo                     |",
			"|     pid,rss,etime,comm,args --sort=-rss |     |",
			"|     head -16 | cut -c1-220                    |",
			"|                                               |",
			"| Asking because: reads /proc/meminfo outside   |",
			"| the workspace                                 |",
			"|                                               |",
			"| Tell kode what to do differently              |",
			"| > use vm_stat_                                |",
			"| enter to send · esc to decline without a note |",
			"| those 2 keys came before you could read this  |",
			"| · press them again                            |",
			"+-----------------------------------------------+",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, hidden, _ := memoryDialog(NewStyles(true)).lines(NewStyles(true), tc.cols, 40, &tc.st)
			if hidden != 0 || strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("dialog (hidden %d):\n%s\nwant:\n%s", hidden, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}

	t.Run("colors draw a rounded box and the selection arrow", func(t *testing.T) {
		t.Parallel()
		got, _, _ := memoryDialog(NewStyles(false)).lines(NewStyles(false), 80, 40, &dialogState{})
		plain := make([]string, len(got))
		for i, row := range got {
			plain[i] = promptSGR.ReplaceAllString(row, "")
			if w := visibleWidth(row); w != 79 {
				t.Errorf("row %d is %d columns, want 79: %q", i, w, plain[i])
			}
		}
		if !strings.HasPrefix(plain[0], "╭─") || !strings.HasSuffix(plain[0], "─╮") || !strings.HasPrefix(plain[len(plain)-1], "╰─") {
			t.Errorf("box corners:\n%s", strings.Join(plain, "\n"))
		}
		if !strings.Contains(strings.Join(plain, "\n"), "│ ❯ 1. Yes") {
			t.Errorf("selection arrow missing:\n%s", strings.Join(plain, "\n"))
		}
	})

	t.Run("a short terminal cuts the body, never the answers", func(t *testing.T) {
		t.Parallel()
		d := memoryDialog(NewStyles(true))
		got, hidden, next := d.lines(NewStyles(true), 50, 18, &dialogState{})
		joined := strings.Join(got, "\n")
		if len(got) > 17 || hidden == 0 || !strings.Contains(joined, "(v to view the rest)") || !strings.Contains(joined, "3. No") {
			t.Errorf("18 rows: %d rows, %d hidden:\n%s", len(got), hidden, joined)
		}
		for next > 0 {
			got, _, next = d.lines(NewStyles(true), 50, 18, &dialogState{from: next, viewed: true})
		}
		if !strings.Contains(strings.Join(got, "\n"), "head -16 | cut -c1-220") {
			t.Errorf("v does not show the end of the command:\n%s", strings.Join(got, "\n"))
		}
	})
}

func TestHelpKeysMentionCtrlOForSubagentDetails(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]HelpKey{
		"classic":    HelpKeys,
		"fullscreen": append(append([]HelpKey(nil), HelpKeys...), FullscreenHelpKeys...),
	} {
		list := FormatKeyList(keys, 120, 0, "")
		if !strings.Contains(list, "ctrl+o") || !strings.Contains(list, "sub-agent details") {
			t.Errorf("%s key list misses ctrl+o:\n%s", name, list)
		}
		if help := FormatHelp(nil, keys, 120); !strings.Contains(help, "ctrl+o") {
			t.Errorf("%s /help misses ctrl+o:\n%s", name, help)
		}
	}
}

func TestDiffLinesHeadersAndHunks(t *testing.T) {
	t.Parallel()

	oldText := "package demo\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"
	newText := "package demo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

	lines, hidden := diffLines("internal/demo/math.go", oldText, newText, -1)
	if hidden != 0 {
		t.Fatalf("hidden = %d with no limit, want 0", hidden)
	}
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.text)
	}
	got := strings.Join(texts, "\n")
	for _, want := range []string{
		"--- a/internal/demo/math.go",
		"+++ b/internal/demo/math.go",
		"@@ -1,5 +1,5 @@",
		"-\treturn a - b",
		"+\treturn a + b",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("diff missing %q:\n%s", want, got)
		}
	}
}

// plainDiff is the unstyled text of a diff, one line per op.
func plainDiff(ops []diffOp) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = op.text
	}
	return out
}

func TestDiffLinesOfUnchangedAndSeparateChanges(t *testing.T) {
	t.Parallel()

	t.Run("identical content has no hunks", func(t *testing.T) {
		t.Parallel()
		ops, hidden := diffLines("a.go", "same\n", "same\n", -1)
		if hidden != 0 || len(ops) != 1 || ops[0].kind != diffMeta || ops[0].text != "(no content changes)" {
			t.Errorf("diffLines(identical) = %+v, hidden %d", ops, hidden)
		}
	})

	t.Run("changes far apart are separate hunks with their own context", func(t *testing.T) {
		t.Parallel()
		oldLines, newLines := make([]string, 20), make([]string, 20)
		for i := range oldLines {
			oldLines[i] = fmt.Sprintf("line %d", i+1)
			newLines[i] = oldLines[i]
		}
		newLines[1], newLines[17] = "changed 2", "changed 18"
		ops, hidden := diffLines("f.txt", strings.Join(oldLines, "\n")+"\n", strings.Join(newLines, "\n")+"\n", -1)
		if hidden != 0 {
			t.Errorf("hidden = %d without a limit", hidden)
		}
		want := "--- a/f.txt\n+++ b/f.txt\n" +
			"@@ -1,5 +1,5 @@\n line 1\n-line 2\n+changed 2\n line 3\n line 4\n line 5\n" +
			"@@ -15,6 +15,6 @@\n line 15\n line 16\n line 17\n-line 18\n+changed 18\n line 19\n line 20"
		if got := strings.Join(plainDiff(ops), "\n"); got != want {
			t.Errorf("diff =\n%s\nwant:\n%s", got, want)
		}
	})
}

func TestDiffLinesOfMovesInsertsDeletesAndLimits(t *testing.T) {
	t.Parallel()

	t.Run("a moved line shows as removed and added, the other stays", func(t *testing.T) {
		t.Parallel()
		ops, _ := diffLines("f.txt", "a\nx\nb\ny\nc\n", "a\nb\nx\ny\nc\n", -1)
		want := "--- a/f.txt\n+++ b/f.txt\n@@ -1,5 +1,5 @@\n a\n-x\n b\n+x\n y\n c"
		if got := strings.Join(plainDiff(ops), "\n"); got != want {
			t.Errorf("diff =\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("a line inserted before a kept one and a removed tail", func(t *testing.T) {
		t.Parallel()
		ops, _ := diffLines("f.txt", "A\nB\n", "X\nA\n", -1)
		want := "--- a/f.txt\n+++ b/f.txt\n@@ -1,2 +1,2 @@\n+X\n A\n-B"
		if got := strings.Join(plainDiff(ops), "\n"); got != want {
			t.Errorf("diff =\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("a limit keeps the headers and counts the body rows it leaves out", func(t *testing.T) {
		t.Parallel()
		newContent := "l1\nl2\nl3\nl4\nl5\n"
		ops, hidden := diffLines("new.txt", "", newContent, 2)
		if hidden != 3 {
			t.Errorf("hidden = %d, want the 3 body rows past the limit", hidden)
		}
		want := "--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1,5 @@\n+l1\n+l2"
		if got := strings.Join(plainDiff(ops), "\n"); got != want {
			t.Errorf("diff =\n%s\nwant:\n%s", got, want)
		}
		all, hidden := diffLines("new.txt", "", newContent, -1)
		if hidden != 0 || len(all) != 8 || all[len(all)-1].text != "+l5" {
			t.Errorf("without a limit: %d ops, hidden %d, last %+v", len(all), hidden, all[len(all)-1])
		}
	})

	t.Run("more changed lines than the LCS matrix holds become deletes then inserts", func(t *testing.T) {
		t.Parallel()
		const n = maxLCSMatrixLines + 100
		oldLines, newLines := make([]string, n), make([]string, n)
		for i := range oldLines {
			oldLines[i] = fmt.Sprintf("old %d", i+1)
			newLines[i] = fmt.Sprintf("new %d", i+1)
		}
		ops, hidden := diffLines("big.txt", strings.Join(oldLines, "\n")+"\n", strings.Join(newLines, "\n")+"\n", -1)
		if hidden != 0 {
			t.Errorf("hidden = %d without a limit", hidden)
		}
		got := plainDiff(ops)
		if len(got) != 3+2*n {
			t.Fatalf("%d diff lines, want 3 headers and %d body rows", len(got), 2*n)
		}
		if got[2] != fmt.Sprintf("@@ -1,%d +1,%d @@", n, n) || got[3] != "-old 1" || got[3+n-1] != fmt.Sprintf("-old %d", n) || got[3+n] != "+new 1" || got[len(got)-1] != fmt.Sprintf("+new %d", n) {
			t.Errorf("diff starts %q and ends %q", got[:4], got[len(got)-2:])
		}
	})
}

// While a note is typed, v is a letter, so no row names it as a key.
func TestNoKeyIsNamedThatIsALetterOfTheNote(t *testing.T) {
	t.Parallel()
	body := strings.Split(strings.Repeat("a line\n", 20), "\n")
	for typing, want := range map[bool]string{false: "lines 1-3 of 21 (v to view the rest)", true: "lines 1-3 of 21"} {
		rows, _ := (&approvalDialog{maxBody: 4}).page(body, 0, 0, 60, &dialogState{typing: typing}, NewStyles(true))
		if got := rows[len(rows)-1]; got != want {
			t.Errorf("typing %v: the last row is %q, want %q", typing, got, want)
		}
	}
}

// What puts the terminal back after a panic takes the lock of the input box, so a key whose
// work panics must not keep it.
func TestAPanicInAKeyGivesTheLockBack(t *testing.T) {
	t.Parallel()
	ed := NewEditor(EditorOptions{
		In: strings.NewReader("hi\r"), Out: &syncBuf{}, Styles: NewStyles(true), Terminal: screenTTY{80, 24},
		OnHistory: func(HistoryEntry) { panic("a fault in what a key does") },
	})
	died := make(chan any, 1)
	go func() {
		defer func() { died <- recover() }()
		_, _ = ed.ReadLine(t.Context(), "> ")
	}()
	select {
	case p := <-died:
		if p == nil {
			t.Error("the key did not panic, so this shows nothing")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the way out waits for the lock that the key has")
	}
}

// A narrow terminal gets a narrow box, not one for 80 columns.
func TestADialogInANarrowTerminal(t *testing.T) {
	t.Parallel()
	out := &syncBuf{}
	ed := NewEditor(EditorOptions{In: strings.NewReader("1"), Out: out, Styles: NewStyles(true), Terminal: screenTTY{18, 24}})
	newDialogSession(ed, memoryDialog(NewStyles(true))).draw()
	if strings.Contains(out.String(), strings.Repeat("-", dialogMinCols)) {
		t.Errorf("the box is wider than %d columns:\n%s", dialogMinCols, out.String())
	}
}
