package lsp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/lsp"
)

// The answer of a location query may be a single location, location links with
// either range field, another JSON value, or a shape the protocol does not have.
func TestQueryReadsEveryLocationShape(t *testing.T) {
	t.Parallel()

	const target = `"uri":"ROOT/b.go","range":` + `{"start":{"line":2,"character":4},"end":{"line":2,"character":5}}`
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"single location object", `{` + target + `}`, "b.go:3:5"},
		{"location link with target range", `[{"targetUri":"ROOT/c.go","targetRange":{"start":{"line":7,"character":1},"end":{"line":7,"character":2}}}]`, "c.go:8:2"},
		{"location link without ranges", `[{"targetUri":"ROOT/d.go"}]`, "d.go:1:1"},
		{"location link with selection range", `[{"targetUri":"ROOT/e.go","targetSelectionRange":{"start":{"line":4,"character":2},"end":{"line":4,"character":3}},"targetRange":{"start":{"line":9,"character":9},"end":{"line":9,"character":10}}}]`, "e.go:5:3"},
		{"not a location", `"some string"`, "no locations found"},
		{"empty object", `{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}}}`, "no locations found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var root string
			body := strings.ReplaceAll(tc.body, queryTestRoot, "ROOT")
			fake := fakeOpts{replies: map[string]func(json.RawMessage) any{
				"textDocument/implementation": answers(&root, body),
			}}
			env := newLSPTestEnv(t, lspEnvOptions{fake: fake})
			root = env.ws.WorktreeRoot
			env.writeFile(t, "a.go", "package a\n")
			out, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryImplementation, Path: "a.go", Line: 1, Column: 1})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if tc.want == "no locations found" {
				if !strings.HasSuffix(out, ": no locations found") {
					t.Errorf("Query = %q, want no locations found", out)
				}
				return
			}
			if !strings.HasSuffix(out, tc.want) {
				t.Errorf("Query = %q, want it to end in %q", out, tc.want)
			}
		})
	}
}

func TestQueryRefusesAGovernedLocationAnswerItCannotDecode(t *testing.T) {
	t.Parallel()

	var root string
	fake := fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/implementation": answers(&root, `[{"uri":5}]`),
	}}
	env := newLSPTestEnv(t, lspEnvOptions{fake: fake})
	root = env.ws.WorktreeRoot
	env.writeFile(t, "a.go", "package a\n")
	_, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryImplementation, Path: "a.go", Line: 1, Column: 1})
	if err == nil || !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Errorf("Query with an invalid location list = %v, want a decode error", err)
	}
}
