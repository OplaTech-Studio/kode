package lsp_test

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
)

// queryTestRoot is the workspace of a query test, in URIs of the fake server.
const queryTestRoot = "ROOT"

// answers returns the same reply, given as JSON, for every request; the file
// URIs in it start with ROOT.
func answers(root *string, body string) func(json.RawMessage) any {
	return func(json.RawMessage) any {
		return json.RawMessage(strings.ReplaceAll(body, queryTestRoot, lsp.FileURI(*root)))
	}
}

func rangeAt(line, col string) string {
	return `{"start":{"line":` + line + `,"character":` + col + `},"end":{"line":` + line + `,"character":` + col + `}}`
}

func TestQueryActions(t *testing.T) {
	t.Parallel()
	unsupported := func(json.RawMessage) any { return errors.New("no such method") }
	const definition, hover, items, callers, callees, docSymbols, symbols = "textDocument/definition", "textDocument/hover",
		"textDocument/prepareCallHierarchy", "callHierarchy/incomingCalls", "callHierarchy/outgoingCalls",
		"textDocument/documentSymbol", "workspace/symbol"
	for _, tc := range []struct {
		name    string
		query   string // after "path":"a.go"
		replies map[string]string
		want    string
	}{
		{"one implementation", `"action":"implementation","line":1,"column":1`,
			map[string]string{"textDocument/implementation": `{"uri":"ROOT/b.go","range":` + rangeAt("2", "4") + `}`},
			"lsp implementation for a.go:1:1 (1 results):\n  b.go:3:5"},
		{"no implementation", `"action":"implementation","line":1,"column":1`,
			map[string]string{"textDocument/implementation": `null`}, "lsp implementation for a.go:1:1: no locations found"},

		{"hover with markup", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `null`, hover: `{"contents":{"kind":"plaintext","value":"func F()\n\tdocs\u001b[2J\u0007"}}`}, "func F()\n\tdocs[2J"},
		{"hover with a list of strings", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `null`, hover: `{"contents":[{"language":"go","value":"func F()"},"docs"]}`}, "func F()\n\ndocs"},
		{"hover on nothing", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `null`, hover: `null`}, "lsp hover for a.go:1:1: nothing known"},
		{"hover is cut between characters", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `null`, hover: `{"contents":"x` + strings.Repeat("é", 4000) + `"}`}, "x" + strings.Repeat("é", 2047) + "\n... (cut)"},
		{"hover on a symbol of a hidden file", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `[{"uri":"ROOT/secret/k.go","range":` + rangeAt("0", "0") + `}]`, hover: `{"contents":"hunter2"}`},
			"lsp_query failed: the symbol is declared in a file the permission rules hide"},
		{"hover when the server finds no definition", `"action":"hover","line":1,"column":1`,
			map[string]string{definition: `[]`, hover: `{"contents":"func F()"}`}, "func F()"},
		{"hover fails closed when definition errors", `"action":"hover","line":1,"column":1`,
			map[string]string{hover: `{"contents":"hunter2"}`}, "lsp_query failed: cannot check whether the symbol is declared in a hidden file: definition lookup failed"},

		{"calls both ways", `"action":"call_hierarchy","line":1,"column":1`,
			map[string]string{
				items: `[{"name":"F","kind":12,"uri":"ROOT/a.go","selectionRange":` + rangeAt("0", "5") + `,"data":7}]`,
				callers: `[{"from":{"name":"G","kind":12,"uri":"ROOT/b.go","selectionRange":` + rangeAt("1", "1") + `},"fromRanges":[` + rangeAt("3", "2") + `,` + rangeAt("4", "2") + `]},
					{"from":{"name":"Secret","kind":12,"uri":"ROOT/secret/k.go","selectionRange":` + rangeAt("1", "1") + `},"fromRanges":[]}]`,
				callees: `[{"to":{"name":"H","kind":6,"detail":"T","uri":"ROOT/c.go","selectionRange":` + rangeAt("8", "0") + `},"fromRanges":[]}]`,
			}, "F is called by (1):\n  b.go:4:3 function G (+1 more calls)\nF calls (1):\n  c.go:9:1 method H: T"},
		{"no calls", `"action":"call_hierarchy","line":1,"column":1`,
			map[string]string{items: `[{"name":"F","kind":12,"uri":"ROOT/a.go"}]`, callers: `null`, callees: `[]`}, "F is called by nothing\nF calls nothing"},
		{"calls of what is no function", `"action":"call_hierarchy","line":1,"column":1`,
			map[string]string{items: `null`}, "lsp call_hierarchy for a.go:1:1: no function there"},

		{"nested symbols", `"action":"document_symbol"`,
			map[string]string{docSymbols: `[{"name":"T","kind":23,"detail":"struct","selectionRange":` + rangeAt("0", "5") + `,"children":[{"name":"f\nx","kind":8,"selectionRange":` + rangeAt("1", "1") + `}]}]`},
			"symbols of a.go (2):\n  1:6 struct T: struct\n    2:2 field f x"},
		{"flat symbols of an older server", `"action":"document_symbol"`,
			map[string]string{docSymbols: `[{"name":"f","kind":99,"containerName":"T","location":{"uri":"ROOT/a.go","range":` + rangeAt("1", "1") + `}}]`},
			"symbols of a.go (1):\n  2:2 f in T"},
		{"no symbols", `"action":"document_symbol"`, map[string]string{docSymbols: `null`}, "lsp (gopls): no symbols in a.go"},

		{"symbols of the project come first, hidden ones not at all", `"action":"workspace_symbol","query":"F"`,
			map[string]string{symbols: `[{"name":"Fprint","kind":12,"location":{"uri":"file:///usr/lib/go/fmt/print.go","range":` + rangeAt("9", "5") + `}},
				{"name":"FKey","kind":14,"location":{"uri":"ROOT/secret/k.go","range":` + rangeAt("3", "6") + `}},
				{"name":"F","kind":12,"location":{"uri":"ROOT/a.go"}}]`},
			"symbols matching \"F\" (2):\n  a.go:1:1 function F\n  /usr/lib/go/fmt/print.go:10:6 function Fprint"},
		{"only hidden symbols", `"action":"workspace_symbol","query":"FKey"`,
			map[string]string{symbols: `[{"name":"FKey","kind":14,"location":{"uri":"ROOT/secret/k.go","range":` + rangeAt("3", "6") + `}}]`},
			`lsp (gopls): no symbol matches "FKey"`},
		{"a symbol search without a name", `"action":"workspace_symbol"`, nil, "lsp_query failed: workspace_symbol needs query, the name to look for"},

		{"a server without the feature", `"action":"implementation","line":1,"column":1`, nil, "lsp_query failed: gopls does not support implementation"},
		{"an unknown action", `"action":"rename"`, nil,
			`lsp_query failed: unknown lsp_query action "rename" (want definition, references, implementation, hover, call_hierarchy, document_symbol, workspace_symbol, diagnostics, code_action)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var root string
			fake := fakeOpts{replies: map[string]func(json.RawMessage) any{}}
			for _, method := range []string{definition, "textDocument/implementation"} {
				fake.replies[method] = unsupported
			}
			for method, body := range tc.replies {
				fake.replies[method] = answers(&root, body)
			}
			env := newLSPTestEnv(t, lspEnvOptions{fake: fake})
			root = env.ws.WorktreeRoot
			env.writeFile(t, "a.go", "package a\n")
			env.writeFile(t, "secret/k.go", "package secret\n")
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Config: config.PermissionsConfig{DefaultMode: "plan", DenyPaths: []string{"secret/"}}, WorktreeRoot: root, HomeKodeDir: env.ws.HomeDir,
			})
			if err != nil {
				t.Fatal(err)
			}
			list, err := lsp.NewProvider(env.mgr, auth, nil).Tools(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			out, err := list[0].Execute(t.Context(), json.RawMessage(`{"path":"a.go",`+tc.query+`}`))
			if err != nil {
				t.Fatal(err)
			}
			if out.Content != tc.want || out.IsError != strings.HasPrefix(tc.want, "lsp_query failed") {
				t.Errorf("IsError = %v\n got: %q\nwant: %q", out.IsError, out.Content, tc.want)
			}
		})
	}
}

// The item of a call hierarchy goes back to the server as it came: a server
// keeps its own data in it.
func TestCallHierarchyReturnsTheServersItem(t *testing.T) {
	t.Parallel()
	const item = `{"name":"F","kind":12,"uri":"file:///x/a.go","data":{"id":[1,2]},"tags":[1]}`
	var asked []string
	record := func(params json.RawMessage) any {
		asked = append(asked, string(params))
		return nil
	}
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/prepareCallHierarchy": func(json.RawMessage) any { return json.RawMessage("[" + item + "]") },
		"callHierarchy/incomingCalls":       record,
		"callHierarchy/outgoingCalls":       record,
	}}})
	env.writeFile(t, "a.go", "package a\n")
	if _, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryCallHierarchy, Path: "a.go", Line: 1, Column: 1}); err != nil {
		t.Fatal(err)
	}
	if want := `{"item":` + item + `}`; len(asked) != 2 || asked[0] != want || asked[1] != want {
		t.Errorf("asked with %q, want twice %s", asked, want)
	}
}

// Every action that waits for the server gives up with a reason and cancels.
func TestQueryGivesUpOnASilentServer(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{callWait: 2 * time.Second}) // a busy machine starts it late
	env.writeFile(t, "a.go", "package a\n")
	_, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDocumentSymbol, Path: filepath.Join(env.ws.WorktreeRoot, "a.go")})
	if err == nil || !strings.Contains(err.Error(), "gopls did not answer document_symbol within 2s") {
		t.Errorf("err = %v", err)
	}
	waitFor(t, "the cancel", func() bool { return env.server(0).hasEvent("$/cancelRequest") })
}
