package ui

import (
	"strings"
	"testing"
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
			"|   2. Yes, and don't ask again for commands starting with `free`, `grep` in  |",
			"|      this project                                                           |",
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
			"|   2. Yes, and don't ask again for commands    |",
			"|      starting with `free`, `grep` in this     |",
			"|      project                                  |",
			"| > 3. No, and tell kode what to do differently |",
			"|      (esc)                                    |",
			"+-----------------------------------------------+",
		}},
		{"the note input", 50, dialogState{typing: true, typed: splitGraphemes("use vm_stat"), ignored: 2}, []string{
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
			"| (ignored 2 keys typed too early)              |",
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
		got, hidden, all := d.lines(NewStyles(true), 50, 18, &dialogState{})
		joined := strings.Join(got, "\n")
		if len(got) > 17 || hidden == 0 || !strings.Contains(joined, "(v to view)") || !strings.Contains(joined, "3. No") {
			t.Errorf("18 rows: %d rows, %d hidden:\n%s", len(got), hidden, joined)
		}
		if len(all) != 5 {
			t.Errorf("v must still print all 5 command rows, got %d", len(all))
		}
	})
}

func TestHelpKeysMentionCtrlOForSubagentDetails(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]HelpKey{
		"classic":    HelpKeys,
		"fullscreen": append(append([]HelpKey(nil), HelpKeys...), FullscreenHelpKeys...),
	} {
		list := FormatKeyList(keys, 120)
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
