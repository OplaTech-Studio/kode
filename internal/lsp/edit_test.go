package lsp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// editAt is a TextEdit in JSON; lines and characters count from 0.
func editAt(fromLine, fromChar, toLine, toChar int, text string) string {
	return fmt.Sprintf(`{"range":{"start":{"line":%d,"character":%d},"end":{"line":%d,"character":%d}},"newText":%q}`,
		fromLine, fromChar, toLine, toChar, text)
}

// newEditEnv is a workspace with lsp_edit, whose server answers as replies say.
func newEditEnv(t *testing.T, replies map[string]string, files map[string]string) (*lspTestEnv, *tools.Registry) {
	t.Helper()
	var root string
	fake := fakeOpts{replies: map[string]func(json.RawMessage) any{}}
	for method, body := range replies {
		fake.replies[method] = answers(&root, body)
	}
	env := newLSPTestEnv(t, lspEnvOptions{fake: fake})
	root = env.ws.WorktreeRoot
	for rel, content := range files {
		env.writeFile(t, rel, content)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "acceptEdits", DenyPaths: []string{"secret/"}},
		WorktreeRoot: root, HomeKodeDir: env.ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(t.Context(), lsp.NewProvider(env.mgr, auth, reg.ChangeFiles)); err != nil {
		t.Fatal(err)
	}
	return env, reg
}

func callTool(t *testing.T, reg *tools.Registry, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute(t.Context(), name, raw)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *lspTestEnv) readFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.ws.WorktreeRoot, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Columns of the protocol count UTF-16 units, and lines end as they do in the
// file.
func TestRenameWritesTheServersEdits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, content, edits, want string }{
		{"after characters outside the BMP", "// é𝄞 x\n", editAt(0, 7, 0, 8, "y"), "// é𝄞 y\n"},
		{"carriage returns stay", "a\r\nx\r\nb\r\n", editAt(1, 0, 1, 1, "y"), "a\r\ny\r\nb\r\n"},
		{"edits in any order", "x x x\n", editAt(0, 4, 0, 5, "z") + "," + editAt(0, 0, 0, 1, "y"), "y x z\n"},
		{"insertions at one place keep their order", "x\n", editAt(0, 0, 0, 0, "1") + "," + editAt(0, 0, 0, 0, "2"), "12x\n"},
		{"an insertion before what is replaced, listed last", "x\n", editAt(0, 0, 0, 1, "y") + "," + editAt(0, 0, 0, 0, "1"), "1y\n"},
		{"the line after the last one is the end", "x", editAt(0, 0, 1, 0, "y\n"), "y\n"},
		{"a column past the end of the line", "x\nb\n", editAt(0, 0, 0, 99, "y"), "y\nb\n"},
		{"several lines at once", "a\nb\nc\nd\n", editAt(1, 0, 3, 0, ""), "a\nd\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg := newEditEnv(t, map[string]string{"textDocument/rename": `{"changes":{"ROOT/a.go":[` + tc.edits + `]}}`}, map[string]string{"a.go": tc.content})
			callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
			out := callTool(t, reg, "lsp_edit", map[string]any{"action": "rename", "path": "a.go", "line": 1, "column": 1, "new_name": "y"})
			if got := env.readFile(t, "a.go"); out.IsError || got != tc.want {
				t.Errorf("file = %q, want %q\n%s", got, tc.want, out.Content)
			}
		})
	}
}

// A rename that cannot be made as a whole changes nothing.
func TestLanguageServerEditsAreRefusedAsAWhole(t *testing.T) {
	t.Parallel()
	good := `"ROOT/b.go":[` + editAt(0, 0, 0, 1, "y") + `]`
	rename := func(body string) map[string]string { return map[string]string{"textDocument/rename": body} }
	for _, tc := range []struct {
		name    string
		replies map[string]string
		args    map[string]any
		want    string
	}{
		{"a file outside the workspace", rename(`{"changes":{` + good + `,"file:///etc/hosts":[` + editAt(0, 0, 0, 0, "y") + `]}}`), nil, "is outside workspace root"},
		{"git metadata", rename(`{"changes":{` + good + `,"ROOT/.git/config":[` + editAt(0, 0, 0, 0, "y") + `]}}`), nil, "access to .git metadata is blocked"},
		{"a file the read rules hide", rename(`{"changes":{` + good + `,"ROOT/secret/k.go":[` + editAt(0, 0, 0, 0, "y") + `]}}`), nil, "it would change secret/k.go: "},
		{"no file at all", rename(`{"changes":{` + good + `,"untitled:1":[` + editAt(0, 0, 0, 0, "y") + `]}}`), nil, "untitled:1, which is no file"},
		{"a file ignored by git", rename(`{"changes":{` + good + `,"ROOT/gen/g.go":[` + editAt(0, 0, 0, 0, "y") + `]}}`), nil, "gen/g.go, which kode does not watch"},
		{"a file to rename", rename(`{"documentChanges":[{"textDocument":{"uri":"ROOT/b.go","version":null},"edits":[` + editAt(0, 0, 0, 1, "y") + `]},{"kind":"rename","oldUri":"ROOT/b.go","newUri":"ROOT/c.go"}]}`), nil, "wants to rename a file"},
		{"a line the file does not have", rename(`{"changes":{` + good + `,"ROOT/a.go":[` + editAt(7, 0, 7, 0, "y") + `]}}`), nil, "line 8 is not in the file"},
		{"a negative position", rename(`{"changes":{"ROOT/a.go":[` + editAt(0, -1, 0, 0, "y") + `]}}`), nil, "is not in the file"},
		{"edits that overlap", rename(`{"changes":{` + good + `,"ROOT/a.go":[` + editAt(0, 0, 0, 2, "y") + `,` + editAt(0, 1, 0, 3, "z") + `]}}`), nil, "two edits overlap"},
		{"an edit back to front", rename(`{"changes":{"ROOT/a.go":[` + editAt(0, 2, 0, 1, "y") + `]}}`), nil, "ends before it starts"},
		{"an answer without edits", rename(`null`), nil, "proposes no change"},
		{"an edit that changes nothing", rename(`{"changes":{"ROOT/a.go":[` + editAt(0, 0, 0, 1, "p") + `]}}`), nil, "proposes no change"},
		{"no new name", nil, map[string]any{"action": "rename"}, "rename needs new_name"},
		{"no title", nil, map[string]any{"action": "code_action"}, "code_action needs title"},
		{"an unknown action", nil, map[string]any{"action": "format"}, `unknown lsp_edit action "format"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{"a.go": "package a\n", "b.go": "x\n", "secret/k.go": "k\n", "gen/g.go": "g\n", ".gitignore": "gen/\n"}
			env, reg := newEditEnv(t, tc.replies, files)
			callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
			args := map[string]any{"path": "a.go", "line": 1, "column": 1, "action": "rename", "new_name": "y"}
			if tc.args != nil {
				delete(args, "new_name")
			}
			for k, v := range tc.args {
				args[k] = v
			}
			out := callTool(t, reg, "lsp_edit", args)
			if !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Errorf("answer = %v %q, want %q", out.IsError, out.Content, tc.want)
			}
			for rel, content := range files {
				if got := env.readFile(t, rel); got != content {
					t.Errorf("%s changed to %q", rel, got)
				}
			}
		})
	}
}

// Line numbers of a file the agent has not read, or read before it changed,
// may name another symbol.
func TestLanguageServerEditsNeedTheFileRead(t *testing.T) {
	t.Parallel()
	env, reg := newEditEnv(t, map[string]string{"textDocument/rename": `{"changes":{"ROOT/b.go":[` + editAt(0, 0, 0, 1, "y") + `]}}`},
		map[string]string{"a.go": "x\n", "b.go": "x\n"})
	args := map[string]any{"action": "rename", "path": "a.go", "line": 1, "column": 1, "new_name": "y"}
	if out := callTool(t, reg, "lsp_edit", args); !out.IsError || !strings.Contains(out.Content, "has to be read first") {
		t.Errorf("an unread file: %q", out.Content)
	}
	callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
	env.writeFile(t, "a.go", "new first line\nx\n")
	if out := callTool(t, reg, "lsp_edit", args); !out.IsError || !strings.Contains(out.Content, "has changed since it was read") {
		t.Errorf("a file that changed since: %q", out.Content)
	}
	if got := env.readFile(t, "b.go"); got != "x\n" {
		t.Errorf("b.go = %q", got)
	}
}

func TestCodeActions(t *testing.T) {
	t.Parallel()
	const list = "textDocument/codeAction"
	edit := `{"changes":{"ROOT/a.go":[` + editAt(0, 0, 0, 1, "y") + `]}}`
	actions := `[
		{"title":"With an edit","kind":"quickfix","edit":` + edit + `,"command":null,"disabled":null},
		{"title":"To resolve","kind":"refactor","data":{"id":1}},
		{"title":"Run tests","command":"tests.run"},
		{"title":"Edit and command","edit":` + edit + `,"command":{"title":"x","command":"y"}},
		{"title":"Not now","disabled":{"reason":"no selection"},"edit":` + edit + `},
		{"title":"Empty","data":null}]`
	for _, tc := range []struct {
		name, title, resolved string
		want                  string // in the answer
		file                  string
	}{
		{"with its edit", "With an edit", "", "updated 1 file:\na.go (+1 -1)", "y\n"},
		{"resolved first", "To resolve", `{"title":"To resolve","edit":` + edit + `}`, "updated 1 file", "y\n"},
		{"resolved to a command", "To resolve", `{"title":"To resolve","edit":` + edit + `,"command":{"title":"x","command":"y"}}`, "runs a command in the server", "x\n"},
		{"resolved to nothing", "To resolve", `null`, "runs a command in the server", "x\n"},
		{"a command", "Run tests", "", `no code action "Run tests" at a.go:1`, "x\n"},
		{"an edit with a command", "Edit and command", "", "no code action", "x\n"},
		{"a disabled one", "Not now", "", "no code action", "x\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			replies := map[string]string{list: actions}
			if tc.resolved != "" {
				replies["codeAction/resolve"] = tc.resolved
			}
			env, reg := newEditEnv(t, replies, map[string]string{"a.go": "x\n"})
			callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
			out := callTool(t, reg, "lsp_edit", map[string]any{"action": "code_action", "path": "a.go", "line": 1, "title": tc.title})
			if got := env.readFile(t, "a.go"); !strings.Contains(out.Content, tc.want) || got != tc.file {
				t.Errorf("a.go = %q, want %q; answer %q, want %q", got, tc.file, out.Content, tc.want)
			}
		})
	}

	env, reg := newEditEnv(t, map[string]string{list: actions}, map[string]string{"a.go": "x\n"})
	out := callTool(t, reg, "lsp_query", map[string]any{"action": "code_action", "path": "a.go", "line": 1})
	want := "code actions at a.go:1 (2), applied by title with lsp_edit:\n  \"With an edit\" quickfix\n  \"To resolve\" refactor\n(2 more only run a command in the server, which kode does not do)"
	if out.Content != want {
		t.Errorf("list = %q\nwant   %q", out.Content, want)
	}
	if env.readFile(t, "a.go") != "x\n" {
		t.Error("listing the actions changed the file")
	}
}

// The server gets the range and the diagnostics of the line, whole.
func TestCodeActionRequest(t *testing.T) {
	t.Parallel()
	asked := make(chan string, 2)
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/codeAction": func(params json.RawMessage) any {
			asked <- string(params)
			return nil
		},
	}}})
	env.writeFile(t, "a.go", "x\n\té𝄞 undefinedIdent\nx\n")
	uri := env.uri("a.go")
	for _, tc := range []struct {
		column int
		want   string
	}{
		{0, `"range":{"start":{"line":1,"character":0},"end":{"line":1,"character":19}}`},
		{3, `"range":{"start":{"line":1,"character":2},"end":{"line":1,"character":2}}`},
	} {
		if _, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: "code_action", Path: "a.go", Line: 2, Column: tc.column}); err != nil {
			t.Fatal(err)
		}
		got := <-asked
		if !strings.Contains(got, tc.want) || !strings.Contains(got, uri) || strings.Count(got, "undefined: undefinedIdent") != 1 {
			t.Errorf("column %d asked with %s", tc.column, got)
		}
	}
}

// The protocol ends a line at a lone carriage return and gopls does not, so a
// position in such a file means one place to the server and another to kode.
func TestAFileWithALoneCarriageReturnIsNotEdited(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"in a line":  "package a\n/* x\ry */\nfunc Foo() {}\n",
		"at the end": "package a\nfunc Foo() {}\r",
		"doubled":    "package a\r\r\nfunc Foo() {}\r\n",
	} {
		env, reg := newEditEnv(t, map[string]string{"textDocument/rename": `{"changes":{"ROOT/a.go":[` + editAt(1, 5, 1, 8, "Renamed") + `]}}`}, map[string]string{"a.go": content})
		callTool(t, reg, "read_file", map[string]any{"path": "a.go"})
		out := callTool(t, reg, "lsp_edit", map[string]any{"action": "rename", "path": "a.go", "line": 1, "column": 1, "new_name": "Renamed"})
		if !out.IsError || !strings.Contains(out.Content, "carriage return") || env.readFile(t, "a.go") != content {
			t.Errorf("%s: %+v left %q", name, out, env.readFile(t, "a.go"))
		}
	}
}

// A concurrent query for the same language refreshes the server's shared disk
// map; an edit computed before that change must still compare against its own
// snapshot and refuse to apply stale coordinates to the newer file.
func TestRenameRefusesStaleEditsAfterConcurrentDiskSync(t *testing.T) {
	t.Parallel()
	inRename, release := make(chan struct{}), make(chan struct{})
	var root string
	staleReply := answers(&root, `{"changes":{"ROOT/b.go":[`+editAt(2, 5, 2, 8, "Bar")+`]}}`)
	env := newLSPTestEnv(t, lspEnvOptions{diagWait: 20 * time.Millisecond, fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/rename": func(params json.RawMessage) any {
			close(inRename)
			<-release
			return staleReply(params)
		},
	}}})
	root = env.ws.WorktreeRoot
	origA := "package a\n\nfunc use() { Foo() }\n"
	origB := "package a\n\nfunc Foo() {}\n"
	env.writeFile(t, "a.go", origA)
	env.writeFile(t, "b.go", origB)
	env.writeFile(t, "c.go", "package a\n\nfunc other() {}\n")

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "acceptEdits"},
		WorktreeRoot: root, HomeKodeDir: env.ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(t.Context(), lsp.NewProvider(env.mgr, auth, reg.ChangeFiles)); err != nil {
		t.Fatal(err)
	}
	callTool(t, reg, "read_file", map[string]any{"path": "a.go"})

	done := make(chan tools.CallOutput, 1)
	go func() {
		done <- callTool(t, reg, "lsp_edit", map[string]any{
			"action": "rename", "path": "a.go", "line": 3, "column": 14, "new_name": "Bar",
		})
	}()
	<-inRename

	// Change b.go on disk, then run a concurrent query on c.go so syncDisk
	// updates client.disk["b.go"] to the newer stamp while rename is in flight.
	changedB := "package a\n\n// extra 1\n// extra 2\nfunc Foo() {}\n"
	env.writeFile(t, "b.go", changedB)
	if _, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "c.go"}); err != nil {
		t.Fatal(err)
	}
	close(release)

	out := <-done
	if !out.IsError || !strings.Contains(out.Content, "b.go changed meanwhile") {
		t.Fatalf("rename after concurrent disk sync = %+v, want refusal about b.go changing", out)
	}
	if got := env.readFile(t, "b.go"); got != changedB {
		t.Fatalf("b.go was corrupted by stale rename coordinates:\n%s", got)
	}
	if got := env.readFile(t, "a.go"); got != origA {
		t.Fatalf("a.go changed unexpectedly:\n%s", got)
	}
}
