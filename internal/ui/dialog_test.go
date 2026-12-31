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

func TestDiffTextOfChanges(t *testing.T) {
	t.Parallel()
	far := numbered(20)
	const n = maxLCSMatrixLines + 100
	for name, c := range map[string]struct {
		before, after, want string
		added, deleted      int
	}{
		"nothing": {"same\n", "same\n", "(no content changes)\n", 0, 0},
		"changes far apart have a context each": {
			far, strings.NewReplacer("line 2\n", "changed 2\n", "line 18\n", "changed 18\n").Replace(far),
			"@@ -1,5 +1,5 @@\n line 1\n-line 2\n+changed 2\n line 3\n line 4\n line 5\n" +
				"@@ -15,6 +15,6 @@\n line 15\n line 16\n line 17\n-line 18\n+changed 18\n line 19\n line 20\n", 2, 2,
		},
		"a moved line is removed and added, the other stays": {"a\nx\nb\ny\nc\n", "a\nb\nx\ny\nc\n", "@@ -1,5 +1,5 @@\n a\n-x\n b\n+x\n y\n c\n", 1, 1},
		"a line before a kept one, and a removed tail":       {"A\nB\n", "X\nA\n", "@@ -1,2 +1,2 @@\n+X\n A\n-B\n", 1, 1},
		"a new file": {"", "l1\nl2\n", "@@ -0,0 +1,2 @@\n+l1\n+l2\n", 2, 0},
		"more lines than are compared one by one": {
			"old\n" + strings.Repeat("a\n", n), "new\n" + strings.Repeat("b\n", n),
			fmt.Sprintf("@@ -1,%d +1,%d @@\n-old\n%s+new\n%s", n+1, n+1, strings.Repeat("-a\n", n), strings.Repeat("+b\n", n)), n + 1, n + 1,
		},
	} {
		if got, added, deleted := DiffText(c.before, c.after); got != c.want || added != c.added || deleted != c.deleted {
			t.Errorf("%s: +%d -%d\n%.600s\nwant +%d -%d:\n%.600s", name, added, deleted, got, c.added, c.deleted, c.want)
		}
	}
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
