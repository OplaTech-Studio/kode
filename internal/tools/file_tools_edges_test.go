package tools_test

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func newEdgeRegistry(t *testing.T) (*testSuiteEnv, *tools.Registry) {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	return env, newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
}

// read_file sends the model to grep for the rest of a long line, so grep shows
// the part that matched.
func TestGrepShowsTheMatchInALongLine(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	e := strings.Repeat("\u1ebf", 2000) // three bytes each
	for name, line := range map[string]string{
		"start.txt":  "needle=1 " + e,
		"middle.txt": e + "needle=2" + e,
		"end.txt":    e + "needle=3",
		"edge.txt":   strings.Repeat("a", 297) + "needle=4" + e,
		"huge.txt":   "begin " + strings.Repeat("b", 1000) + "needle=5",
	} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, line+"\n")
	}
	out := execToolOK(t, reg, "grep", map[string]any{"pattern": `needle=\d`})
	if !utf8.ValidString(out.Content) {
		t.Errorf("the output is not valid UTF-8: %q", out.Content)
	}
	for _, want := range []string{"start.txt\n1:needle=1 ", "needle=2", "needle=3", "needle=4", "needle=5"} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("grep does not show %q:\n%s", want, out.Content)
		}
	}
	for line := range strings.SplitSeq(out.Content, "\n") {
		if len(line) > 350 {
			t.Errorf("a line of %d bytes: %.80s", len(line), line)
		}
	}
	whole := execToolOK(t, reg, "grep", map[string]any{"pattern": "begin.*"})
	if !strings.Contains(whole.Content, "huge.txt\n1:begin bbb") {
		t.Errorf("a match longer than the excerpt is not shown from its start:\n%s", whole.Content)
	}
}

// A terminal opens in the home of the user, so that is where many start kode.
func TestASearchInTheHomeLeavesSecretsAlone(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.ws.UserHomeDir = env.ws.WorktreeRoot
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	for _, name := range []string{".ssh/config", ".zsh_history", ".config/gh/hosts.yml", ".config/app/app.yml", "notes/wifi.md"} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, "password\n")
	}
	const note = "credentials and private data of the user are there: .config/gh, .ssh, .zsh_history;"
	for tool, args := range map[string]map[string]any{"grep": {"pattern": "password"}, "glob": {"pattern": "**/*"}} {
		out := execToolOK(t, reg, tool, args).Content
		if !strings.Contains(out, "app.yml") || !strings.Contains(out, "wifi.md") || strings.Contains(out, "hosts.yml") || strings.Contains(out, ".ssh/config") || !strings.Contains(out, note) {
			t.Errorf("%s: %s", tool, out)
		}
	}
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "password", "path": ".ssh"}); !strings.Contains(out.Content, ".ssh/config") {
		t.Errorf("a search of the place itself: %s", out.Content)
	}
}

// Who asks what their documents say of something must not hear that they say nothing.
func TestGrepNamesThePDFsItDidNotSearch(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "book.pdf", "%PDF-1.7\n% softmax in a stream that is packed\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "tool.bin", "\x00softmax")
	out := execToolOK(t, reg, "grep", map[string]any{"pattern": "softmax"})
	if want := "no matches found for pattern softmax\n(not searched: book.pdf (a PDF, whose text read_file shows))"; out.Content != want {
		t.Errorf("%q, want %q", out.Content, want)
	}
}

// Files are searched at the same time, and shown in their order up to the limit.
func TestGrepKeepsTheOrderOfManyFiles(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	var want strings.Builder
	for i := range 250 {
		name := fmt.Sprintf("f%03d.txt", i)
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, strings.Repeat("x\n", i%7)+"needle\n"+strings.Repeat("y\n", 3000*(i%3))+"needle\n")
		if i < 100 {
			_, _ = fmt.Fprintf(&want, "%[1]s:%[2]d:needle\n%[1]s:%[3]d:needle\n", name, i%7+1, i%7+2+3000*(i%3))
		}
	}
	out := execToolOK(t, reg, "grep", map[string]any{"pattern": "needle"})
	if want.WriteString("... (300 more matches omitted; narrow path or include filter)"); out.Content != want.String() || out.Summary != "500 matches" {
		t.Errorf("%s: %q", out.Summary, out.Content)
	}
}

// An accent can be a letter of its own, in a text copied out of a PDF and in the names that
// Finder gives. What a model writes has it in the letter, and must find both.
func TestSearchFindsAccentsHoweverTheyAreWritten(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	apart := strings.NewReplacer("à", "a\u0300", "ạ", "a\u0323", "ậ", "a\u0323\u0302", "ế", "e\u0302\u0301", "ợ", "o\u031b\u0323", "ê", "e\u0302").Replace
	whole := func(s string) string { return s }
	writeWorktreeFile(t, env.ws.WorktreeRoot, apart("bài tập 1.md"), apart("đạo hàm của hàm hợp\n"))
	writeWorktreeFile(t, env.ws.WorktreeRoot, "bài tập 2.md", "đạo hàm của tổng\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "long.md", apart(strings.Repeat("ế", 400)+"đạo hàm riêng\n"))
	writeWorktreeFile(t, env.ws.WorktreeRoot, "latin.md", "th\xe9or\xe8me\n")
	for _, form := range []func(string) string{whole, apart} {
		out := execToolOK(t, reg, "grep", map[string]any{"pattern": form("đạo hàm")})
		for _, want := range []string{"hợp", "tổng", "riêng"} {
			if !strings.Contains(out.Content, want) && !strings.Contains(out.Content, apart(want)) {
				t.Errorf("grep does not find the line with %q:\n%s", want, out.Content)
			}
		}
		if out := execToolOK(t, reg, "glob", map[string]any{"pattern": form("**/bài tập*")}); !strings.Contains(out.Content, "1.md") || !strings.Contains(out.Content, "2.md") {
			t.Errorf("glob: %q", out.Content)
		}
		if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "hàm", "include": form("bài*")}); out.Summary != "2 matches" {
			t.Errorf("grep include: %q", out.Content)
		}
	}
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "théorème"}); !strings.Contains(out.Content, "latin.md (not UTF-8") {
		t.Errorf("grep says nothing of a file whose accents it cannot read: %q", out.Content)
	}
	if out := execToolOK(t, reg, "grep", map[string]any{"pattern": "^th.or.me"}); strings.Contains(out.Content, "not searched") || out.Summary != "1 matches" {
		t.Errorf("grep: %q", out.Content)
	}
}

func TestShellRiskLabelIsValidUTF8(t *testing.T) {
	t.Parallel()
	_, reg := newEdgeRegistry(t)
	_, label := reg.Risk("bash", mustJSON(t, map[string]any{"command": "echo a" + strings.Repeat("\u1ebf", 60)}))
	if !utf8.ValidString(label) {
		t.Errorf("label = %q", label)
	}
}

func TestFileWithTheLongestNameIsEdited(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	name := strings.Repeat("n", 252) + ".md"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "docs/"+name, "one\n")
	execToolOK(t, reg, "read_file", map[string]any{"path": "docs/" + name})
	execToolOK(t, reg, "edit_file", map[string]any{"path": "docs/" + name, "old_text": "one", "new_text": "two"})
}

// A model that read only the first lines learns that it replaced all of them.
func TestWriteFileReportsHowManyLinesItReplaced(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "big.txt", strings.Repeat("line\n", 600))
	execToolOK(t, reg, "read_file", map[string]any{"path": "big.txt"})
	out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "big.txt", "content": "short\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file: %v %s", err, out.Content)
	}
	if out.Content != "updated big.txt (+1 -600 lines)" {
		t.Errorf("write_file says %q", out.Content)
	}
}

// read_file shows neither CRLF nor a byte order mark, so a model that writes the file anew
// cannot know of them. Excel and the PowerShell of Windows take a file without its mark for
// one in another encoding.
func TestWriteFileKeepsWhatTheModelDoesNotSee(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ before, content, want, says string }{
		"CRLF":                    {"a\r\nb\r\n", "a\nc\n", "a\r\nc\r\n", "keeps its CRLF line ends;"},
		"mostly CRLF":             {"a\r\nb\nc\r\n", "a\nc\n", "a\r\nc\r\n", "keeps its CRLF"},
		"mostly LF":               {"a\nb\nc\r\nd\n", "a\nc\n", "a\nc\n", ""},
		"a mark":                  {"\ufeffa;đ\n", "a;ê\n", "\ufeffa;ê\n", "keeps its byte order mark;"},
		"a mark that is sent":     {"\ufeffa\n", "\ufeffb\n", "\ufeffb\n", ""},
		"both":                    {"\ufeffa\r\n", "b\n", "\ufeffb\r\n", "keeps its byte order mark and its CRLF line ends"},
		"line ends that are sent": {"a\r\nb\r\n", "a\r\nc\n", "a\r\nc\n", ""},
		"the same text":           {"a\r\nb\r\n", "a\nb\n", "a\r\nb\r\n", "nothing was written\n[kode: the file keeps its CRLF"},
		"an empty file":           {"", "a\nb\n", "a\nb\n", ""},
		"an emptied file":         {"a\r\n", "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, reg := newEdgeRegistry(t)
			writeWorktreeFile(t, env.ws.WorktreeRoot, "f", tc.before)
			execToolOK(t, reg, "read_file", map[string]any{"path": "f"})
			out := execToolOK(t, reg, "write_file", map[string]any{"path": "f", "content": tc.content})
			got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "f"))
			if err != nil || string(got) != tc.want {
				t.Errorf("the file holds %q (%v), want %q", got, err, tc.want)
			}
			if !strings.Contains(out.Content, tc.says) || strings.Contains(out.Content, "[kode:") != (tc.says != "") {
				t.Errorf("write_file says %q", out.Content)
			}
		})
	}
}

// What a model reads of a file in an older encoding has lost its accents, and what it writes
// is UTF-8.
func TestAFileInAnotherEncodingIsNotSpoilt(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	const latin = "th\xe9or\xe8me un\nligne deux\n"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "l.txt", latin)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "damaged.txt", "ligne \xe9\nđạo hàm\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "u.reg", "\xff\xfea\x00\n\x00")
	holds := func(name, want string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, name)); err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
		}
	}
	for what, text := range map[string]string{
		"read_file": execToolOK(t, reg, "read_file", map[string]any{"path": "l.txt"}).Content,
		"a mention": reg.ExpandMentions(t.Context(), "see @l.txt").Prompt,
	} {
		if !strings.Contains(text, "is not in UTF-8") {
			t.Errorf("%s does not say what the file is:\n%s", what, text)
		}
	}
	for tool, calls := range map[string][]map[string]any{
		"edit_file": {
			{"old_text": "th\ufffdor\ufffdme un", "new_text": "x"}, {"old_text": "théorème", "new_text": "x"}, {"old_text": "deux", "new_text": "é"},
			{"edits": edits{{"old_text": "deux", "new_text": "2"}, {"old_text": "ligne", "new_text": "é"}}},
		},
		"write_file": {{"content": "th\ufffdor\ufffdme deux\n"}, {"content": "théorème deux\n"}},
	} {
		for _, args := range calls {
			args["path"] = "l.txt"
			if out, err := reg.Execute(t.Context(), tool, mustJSON(t, args)); err != nil || !out.IsError || !strings.Contains(out.Content, "l.txt is not in UTF-8") {
				t.Errorf("%s %v: %+v, %v", tool, args, out, err)
			}
			holds("l.txt", latin)
		}
	}
	execToolOK(t, reg, "edit_file", map[string]any{"path": "l.txt", "old_text": "ligne deux", "new_text": "ligne trois"})
	holds("l.txt", "th\xe9or\xe8me un\nligne trois\n")

	if out := execToolOK(t, reg, "read_file", map[string]any{"path": "damaged.txt"}); strings.Contains(out.Content, "is not in UTF-8") {
		t.Errorf("a UTF-8 file with one wrong byte: %s", out.Content)
	}
	execToolOK(t, reg, "edit_file", map[string]any{"path": "damaged.txt", "old_text": "đạo hàm", "new_text": "tích phân"})
	holds("damaged.txt", "ligne \xe9\ntích phân\n")

	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "u.reg"}))
	if exp := reg.ExpandMentions(t.Context(), "see @u.reg"); err != nil || !strings.Contains(out.Content, "text in UTF-16 (6 bytes)") || len(exp.Notices) != 1 || !strings.Contains(exp.Notices[0].Detail, "UTF-16") {
		t.Errorf("UTF-16: %+v, %+v, %v", out, exp.Notices, err)
	}
}

// CLAUDE.md is often a link to AGENTS.md. Who read the one may change the other at once.
func TestAChangeThroughALinkNamesTheFile(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "docs/AGENTS.md", "rules\n")
	if err := os.Symlink("docs/AGENTS.md", filepath.Join(env.ws.WorktreeRoot, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "CLAUDE.md"})
	edit := map[string]any{"path": "CLAUDE.md", "old_text": "rules", "new_text": "new rules"}
	for tool, args := range map[string]map[string]any{"edit_file": edit, "write_file": {"path": "CLAUDE.md", "content": "x"}, "delete_file": {"path": "CLAUDE.md"}} {
		if out, err := reg.Execute(t.Context(), tool, mustJSON(t, args)); err != nil || !out.IsError || !strings.Contains(out.Content, "CLAUDE.md is a symbolic link to docs/AGENTS.md. To change the file, name that one") {
			t.Errorf("%s: %+v, %v", tool, out, err)
		}
	}
	edit["path"] = "docs/AGENTS.md"
	execToolOK(t, reg, "edit_file", edit)
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "CLAUDE.md")); err != nil || string(got) != "new rules\n" {
		t.Errorf("the link leads to %q, %v", got, err)
	}
}

// Nobody can tell the two ways apart to write an accent, so a name in the other one means the
// same file, and a write makes no second one. On macOS they are one name already.
func TestANameIsFoundHoweverItsAccentsAreWritten(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	root := env.ws.WorktreeRoot
	letters := []string{"à", "a\u0300", "ậ", "a\u0323\u0302", "ờ", "o\u031b\u0300", "ả", "a\u0309", "ú", "u\u0301"}
	apart := strings.NewReplacer(letters...).Replace
	slices.Reverse(letters)
	whole := strings.NewReplacer(letters...).Replace
	writeWorktreeFile(t, root, apart("bài tập/lời giải.md"), "một\n")
	writeWorktreeFile(t, root, "ghi chú.md", "một\n")
	for _, name := range []string{"bài tập/lời giải.md", apart("ghi chú.md")} {
		if out := execToolOK(t, reg, "read_file", map[string]any{"path": name}); !strings.Contains(out.Content, "một") {
			t.Errorf("read_file: %s", out.Content)
		}
		execToolOK(t, reg, "edit_file", map[string]any{"path": name, "old_text": "một", "new_text": "hai"})
		execToolOK(t, reg, "write_file", map[string]any{"path": filepath.Join(root, name), "content": "ba\n"})
		if exp := reg.ExpandMentions(t.Context(), `see @"`+name+`"`); !strings.Contains(exp.Prompt, "\tba") {
			t.Errorf("a mention: %+v", exp)
		}
	}
	execToolOK(t, reg, "write_file", map[string]any{"path": "bài tập/đề mới/một.md", "content": "x\n"})
	var names []string
	_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, _ error) error {
		rel, _ := filepath.Rel(root, p)
		names = append(names, whole(rel))
		return nil
	})
	want := []string{".", "bài tập", "bài tập/lời giải.md", "bài tập/đề mới", "bài tập/đề mới/một.md", "ghi chú.md"}
	slices.Sort(names)
	if slices.Sort(want); !slices.Equal(names, want) {
		t.Errorf("there are %q, want %q", names, want)
	}
}

// A dotfile often lies in a repository and, as a hard link, in the home.
func TestTheOtherNameOfAChangedFileIsTold(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "zshrc", "one\n")
	if err := os.Link(filepath.Join(root, "zshrc"), filepath.Join(root, "other")); err != nil {
		t.Fatal(err)
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "zshrc"})
	if out := execToolOK(t, reg, "edit_file", map[string]any{"path": "zshrc", "old_text": "one", "new_text": "two"}); !strings.Contains(out.Content, "had a second name") {
		t.Errorf("the first edit says %q", out.Content)
	}
	if out := execToolOK(t, reg, "edit_file", map[string]any{"path": "zshrc", "old_text": "two", "new_text": "three"}); strings.Contains(out.Content, "second name") {
		t.Errorf("the second edit says %q", out.Content)
	}
}

// A task in a worktree of its own hears of files by their place in the main checkout. It was
// told to make them in the project and to have the user copy them there.
func TestAPathOfTheMainCheckoutIsTranslated(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.ws.ProjectRoot = filepath.Join(filepath.Dir(env.ws.WorktreeRoot), "main")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "src/a.go", "package a\n")
	for path, want := range map[string]string{
		env.ws.ProjectRoot + "/src/a.go":   "the path there is src/a.go",
		env.ws.ProjectRoot + "/src/new.go": "the path there is src/new.go",
		env.ws.ProjectRoot + "/gone/a.go":  "is outside the project",
		env.ws.ProjectRoot + "2/src/a.go":  "is outside the project",
	} {
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": path, "content": "x"}))
		if err != nil || !out.IsError || !strings.Contains(out.Content, want) {
			t.Errorf("%s: %+v, %v", path, out, err)
		}
	}
}
