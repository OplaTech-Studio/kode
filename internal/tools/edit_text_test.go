package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type edits = []map[string]any

func TestEditFileMakesSeveralReplacements(t *testing.T) {
	t.Parallel()

	const goFile = "package p\n\nfunc a() {\n\tif x {\n\t\treturn\n\t}\n}\n"
	for _, tc := range []struct {
		name, content string
		args          map[string]any
		want          string // "" for a refusal, which leaves the file alone
		says          string
	}{
		{"every occurrence", "a b a\na\n", map[string]any{"old_text": "a", "new_text": "aa", "replace_all": true}, "aa b aa\naa\n", "replaced 3 occurrences"},
		{"every occurrence of one", "a b\n", map[string]any{"old_text": "b", "new_text": "", "replace_all": true}, "a \n", "replaced 1 occurrence"},
		{"none of all", "a b\n", map[string]any{"old_text": "c", "new_text": "d", "replace_all": true}, "", "old_text not found"},
		{"overlapping occurrences go left to right", "aaa\n", map[string]any{"old_text": "aa", "new_text": "b", "replace_all": true}, "ba\n", "replaced 1 occurrence"},
		{"every occurrence keeps its line end", "x\r\ny\nx\r\nz\r\n", map[string]any{"old_text": "x\n", "new_text": "1\n2\n", "replace_all": true}, "1\r\n2\r\ny\n1\r\n2\r\nz\r\n", "replaced 2"},
		{"several edits in order", "one two\n", map[string]any{"edits": edits{{"old_text": "one", "new_text": "two"}, {"old_text": "two two", "new_text": "done"}}}, "done\n", "updated"},
		{"edits that each replace all", "a b a b\n", map[string]any{"edits": edits{{"old_text": "a", "new_text": "c", "replace_all": true}, {"old_text": "b", "new_text": "d", "replace_all": true}}}, "c d c d\n", "edit 2 of 2: replaced 2"},
		{"one bad edit undoes the others", "one two\n", map[string]any{"edits": edits{{"old_text": "one", "new_text": "1"}, {"old_text": "three", "new_text": "3"}}}, "", "edit 2 of 2: old_text not found in file; no edit was made"},
		{"an edit of what an earlier one changed", "one two\n", map[string]any{"edits": edits{{"old_text": "one", "new_text": "1"}, {"old_text": "one two", "new_text": "3"}}}, "", "It was there until an earlier edit of this call changed it"},
		{"an ambiguous edit among others", "a a b\n", map[string]any{"edits": edits{{"old_text": "b", "new_text": "c"}, {"old_text": "a", "new_text": "d"}}}, "", "edit 2 of 2: old_text matched 2 locations"},
		{"no new text", "a b\n", map[string]any{"old_text": "a", "content": "c"}, "", "new_text is missing"},
		{"no new text in one of several", "a b\n", map[string]any{"edits": edits{{"old_text": "a", "new_text": "c"}, {"old_text": "b"}}}, "", "edit 2 of 2: new_text is missing"},
		{"an empty new text takes the old one out", "a b\n", map[string]any{"old_text": "a ", "new_text": ""}, "b\n", "updated"},
		{"the names of other agents", "a b\n", map[string]any{"old_string": "a", "new_string": "c < d"}, "c < d b\n", "updated"},
		{"one name of theirs", "a b\n", map[string]any{"old_text": "a", "new_string": "c"}, "c b\n", "updated"},
		{"their names in edits", "a b\n", map[string]any{"edits": edits{{"old_string": "a", "new_string": "c"}, {"old_string": "b", "new_string": ""}}}, "c \n", "updated"},
		{"values as text", "a b a\n", map[string]any{"old_text": "a", "new_text": "c", "replace_all": "true"}, "c b c\n", "replaced 2"},
		{"edits as text", "a b\n", map[string]any{"edits": `[{"old_text": "a", "new_text": "c"}]`}, "c b\n", "updated"},
		{"one edit that is no list", "a b\n", map[string]any{"edits": map[string]any{"old_text": "a", "new_text": "c"}}, "c b\n", "updated"},
		{"text that is a number stays text", "1 2\n", map[string]any{"old_text": "1", "new_text": "true", "replace_all": "false"}, "true 2\n", "updated"},
		{"a value that is none", "a b\n", map[string]any{"old_text": "a", "new_text": "c", "replace_all": "maybe"}, "", "cannot unmarshal string"},
		{"both forms", "a b\n", map[string]any{"old_text": "a", "new_text": "c", "edits": edits{{"old_text": "b", "new_text": "d"}}}, "", "not both"},
		{"neither form", "a b\n", map[string]any{}, "", "old_text must not be empty"},
		{"an edit without old text", "a b\n", map[string]any{"edits": edits{{"old_text": "a", "new_text": "c"}, {"new_text": "d"}}}, "", "edit 2 of 2: old_text must not be empty"},
		{"one that changes nothing among others", "a b\n", map[string]any{"edits": edits{{"old_text": "a", "new_text": "a"}, {"old_text": "b", "new_text": "c"}}}, "a c\n", "edit 1 of 2: changed nothing"},
		{"an edit that changes nothing", "a b\n", map[string]any{"edits": edits{{"old_text": "a", "new_text": "a"}}}, "", "identical"},
		{"a result too large to read back", strings.Repeat("a", 2000), map[string]any{"old_text": "a", "new_text": strings.Repeat("b", 6000), "replace_all": true}, "", "over the 10 MiB"},

		{"the line numbers of read_file in both texts", goFile, map[string]any{"old_text": "4\t\tif x {\n5\t\t\treturn\n", "new_text": "4\t\tif y {\n5\t\t\tpanic(1)\n"},
			"package p\n\nfunc a() {\n\tif y {\n\t\tpanic(1)\n\t}\n}\n", "without the line numbers of read_file"},
		{"the line numbers in the old text only", goFile, map[string]any{"old_text": "if x {\n5\t\t\treturn", "new_text": "if y {\n\t\treturn"},
			"package p\n\nfunc a() {\n\tif y {\n\t\treturn\n\t}\n}\n", "without the line numbers of read_file"},
		{"the number of one line", goFile, map[string]any{"old_text": "5\t\t\treturn", "new_text": "\t\treturn 1"}, strings.Replace(goFile, "return", "return 1", 1), "without the line numbers"},
		{"a number that is another line's", goFile, map[string]any{"old_text": "6\t\t\treturn", "new_text": "\t\treturn 1"}, "", "It is there without the line numbers"},
		{"line numbers on some new lines", goFile, map[string]any{"old_text": "4\t\tif x {\n5\t\t\treturn", "new_text": "4\t\tif y {\n\t\tx()\n5\t\t\treturn"}, "", "It is there without the line numbers"},
		{"a column of numbers is no line number", "7\ta\n8\tb\n", map[string]any{"old_text": "7\tb", "new_text": "7\tc"}, "", "old_text not found"},

		{"curly quotes that stay", "He said \u201chello\u201d, it\u2019s fine.\n", map[string]any{"old_text": "He said \"hello\", it's fine.", "new_text": "He said \"bye\", it's fine."}, "He said \u201cbye\u201d, it\u2019s fine.\n", "what stays of it is as it was"},
		{"curly quotes that would go", "say \u201ca\u201d \u201cb\u201d.\n", map[string]any{"old_text": "say \"a\" \"b\".", "new_text": "say \"c\" \"d\"."}, "", "It is there but for its quotes, dashes, blanks or accents"},
		{"a blank that does not break", "# A\u00a0title\r\ntext\r\n", map[string]any{"old_text": "# A title\ntext", "new_text": "# A title\nwords\nmore"}, "# A\u00a0title\r\nwords\r\nmore\r\n", "what stays of it is as it was"},
		{"text that looks the same twice", "it\u2019s\nit\u2019s\n", map[string]any{"old_text": "it's", "new_text": "is"}, "", "old_text not found"},
		{"straight where the file has both", "it\u2019s it's\n", map[string]any{"old_text": "it's", "new_text": "is"}, "it\u2019s is\n", "updated"},
		{"accents apart from their letter", "đạo hàm của hàm hợp\n", map[string]any{"old_text": "đạo hàm của hàm hợp", "new_text": "đạo hàm của hàm số"}, "đạo hàm của hàm số\n", "what stays of it is as it was"},
		{"accents apart in the old text", "hàm hợp\n", map[string]any{"old_text": "hàm hợp", "new_text": "hàm số"}, "hàm số\n", "what stays of it is as it was"},
		{"a piece of a letter", "a\u0301b\n", map[string]any{"old_text": "b", "new_text": "c"}, "a\u0301c\n", "updated"},

		{"an edit that was made before", goFile, map[string]any{"old_text": "func b() {\n\tif x {", "new_text": "func a() {\n\tif x {"}, "", "new_text is there, from line 3 on"},
		{"an empty file", "", map[string]any{"old_text": "a", "new_text": "b"}, "", "it is empty, and write_file fills it"},
		{"escaped twice", goFile, map[string]any{"old_text": `func a() {\n\tif x {`, "new_text": "x"}, "", "escaped twice"},

		{"the tab of read_file in both texts", goFile, map[string]any{"old_text": "if x {\n\t\t\treturn\n\t\t}", "new_text": "if y {\n\t\t\tpanic(1)\n\t\t}"},
			"package p\n\nfunc a() {\n\tif y {\n\t\tpanic(1)\n\t}\n}\n", "without the tab that read_file puts"},
		{"an exact match keeps its tabs", "a\n\tb\n\t\tb\n", map[string]any{"old_text": "a\n\tb", "new_text": "a\n\tc"}, "a\n\tc\n\t\tb\n", "updated"},
		{"a new text without the tab is not guessed at", goFile, map[string]any{"old_text": "if x {\n\t\t\treturn\n\t\t}", "new_text": "if y {\n\t}"}, "", "old_text not found"},
		{"an old text with it on one line only", goFile, map[string]any{"old_text": "func a() {\n\t\tif x {\n}", "new_text": "x"}, "", "old_text not found"},
		{"the tab does not make a match unique", "a\nb\na\nb\n", map[string]any{"old_text": "a\n\tb", "new_text": "c"}, "", "matched 2 locations"},
		{"the tab in one of several edits", goFile, map[string]any{"edits": edits{{"old_text": "package p", "new_text": "package q"}, {"old_text": "\t}\n\t}", "new_text": "\t}\n\t\t// end\n\t}"}}},
			"package q\n\nfunc a() {\n\tif x {\n\t\treturn\n\t}\n\t// end\n}\n", "edit 2 of 2: matched without the tab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "f", tc.content)
			execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
			tc.args["path"] = "f"
			out, err := reg.Execute(context.Background(), "edit_file", mustJSON(t, tc.args))
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = tc.content
			}
			got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "f"))
			if err != nil || string(got) != want {
				t.Errorf("the file is %q (err %v), want %q", got, err, want)
			}
			if out.IsError != (tc.want == "") || !strings.Contains(out.Content, tc.says) {
				t.Errorf("edit_file said %q (error %v), want %q", out.Content, out.IsError, tc.says)
			}
		})
	}
}

// The person sees the result of every edit in one dialog, and a file that
// changed while it was open is not touched.
func TestSeveralEditsAreApprovedAsOne(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "default")
	path := filepath.Join(env.ws.WorktreeRoot, "f")
	var shown []string
	meanwhile := func() {}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(p ui.EditPrompt) (ui.ApprovalResult, error) {
			shown = append(shown, p.OldContent+">"+p.NewContent)
			meanwhile()
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
	})
	call := mustJSON(t, map[string]any{"path": "f", "edits": edits{{"old_text": "a", "new_text": "b"}, {"old_text": "c", "new_text": "d"}}})

	writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "a c")
	execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
	if out, err := reg.Execute(context.Background(), "edit_file", call); err != nil || out.IsError {
		t.Fatalf("%+v, %v", out, err)
	}
	writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "a c")
	execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
	meanwhile = func() { writeWorktreeFile(t, env.ws.WorktreeRoot, "f", "a c, and more") }
	out, err := reg.Execute(context.Background(), "edit_file", call)
	if err != nil || !out.IsError || !strings.Contains(out.Content, "changed since it was read") {
		t.Errorf("a file changed under the dialog: %+v, %v", out, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "a c, and more" {
		t.Errorf("the file is %q", got)
	}
	if len(shown) != 2 || shown[0] != "a c>b d" {
		t.Errorf("dialogs %q", shown)
	}
}
