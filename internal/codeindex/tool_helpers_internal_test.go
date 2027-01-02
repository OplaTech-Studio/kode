package codeindex

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestSymbolPreviewCapsNamesAndSkipsMembersAfterFour(t *testing.T) {
	t.Parallel()

	if got := symbolPreview(nil); got != "" {
		t.Errorf("symbolPreview(nil) = %q, want empty", got)
	}
	var top []SymbolOutline
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		top = append(top, SymbolOutline{Name: name, TopLevel: true})
	}
	top = append(top, SymbolOutline{Name: "Method", Kind: "method"})
	if got := symbolPreview(top); got != ": a, b, c, d, e, f (+2 more)" {
		t.Errorf("symbolPreview(7 top + method) = %q", got)
	}
	members := []SymbolOutline{
		{Name: "t1", TopLevel: true}, {Name: "t2", TopLevel: true}, {Name: "t3", TopLevel: true},
		{Name: "m1", Kind: "method"}, {Name: "m2", Kind: "method"},
	}
	if got := symbolPreview(members); !strings.HasPrefix(got, ": t1, t2, t3, m1") || !strings.Contains(got, "(+1 more)") {
		t.Errorf("symbolPreview with members = %q", got)
	}
}

func TestCapOutputCutsALineWithoutNewlines(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("x", maxToolOutputBytes+100)
	got := capOutput(body)
	if len(got) < maxToolOutputBytes || !strings.Contains(got, "outline truncated at 32 KB") {
		t.Fatalf("capOutput result (%d bytes) does not carry the truncation note", len(got))
	}
	if len(got) > maxToolOutputBytes+256 {
		t.Errorf("capOutput length = %d, want near the ceiling", len(got))
	}
	if got := capOutput("short"); got != "short" {
		t.Errorf("capOutput(short) = %q", got)
	}
}

func TestSearchFailureAndToolRiskLabels(t *testing.T) {
	t.Parallel()

	out := searchFailureOutput(errors.New("index unavailable"))
	if !out.IsError || !strings.Contains(out.Content, "index unavailable") {
		t.Errorf("searchFailureOutput = %+v", out)
	}
	ro := &readOutlineTool{}
	risk, label := ro.Risk([]byte(`{"path":" pkg/main.go "}`))
	if risk != tools.RiskReadOnly || label != "read_outline pkg/main.go" {
		t.Errorf("read_outline Risk = %v, %q", risk, label)
	}
	ss := &semanticSearchTool{}
	_, label = ss.Risk([]byte(`{"query":"  "}`))
	if label != "semantic_search: " {
		t.Errorf("empty query label = %q", label)
	}
	long := strings.Repeat("q", maxSnippetLineBytes)
	_, label = ss.Risk([]byte(`{"query":"` + long + `"}`))
	if !strings.HasSuffix(label, "...") || len(label) > len("semantic_search: ")+80 {
		t.Errorf("long query label = %q", label)
	}
}

func TestGuardsOrOutputNamesTheBrokenWorkspace(t *testing.T) {
	t.Parallel()

	idx := &Indexer{ws: config.WorkspacePaths{WorktreeRoot: filepath.Join(t.TempDir(), "missing")}}
	if guards, out := idx.guardsOrOutput("read_outline"); guards != nil || out == nil || !out.IsError ||
		!strings.HasPrefix(out.Content, "read_outline: ") {
		t.Errorf("guardsOrOutput with prefix = %v, %+v", guards, out)
	}
	if _, out := idx.guardsOrOutput(""); out == nil || strings.HasPrefix(out.Content, ": ") {
		t.Errorf("guardsOrOutput without prefix = %+v", out)
	}
}

func TestRootReadHelpersRefuseMissingBinaryAndOversizedFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for rel, body := range map[string][]byte{
		"ok.go":  []byte("package ok"),
		"bin.go": []byte("package b\x00in"),
		"big.go": []byte(strings.Repeat("a", defaultMaxIndexedFileBytes+10)),
	} {
		if err := os.WriteFile(filepath.Join(dir, rel), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	if _, out := statInRoot(root, "missing.go", "missing.go"); out == nil || !out.IsError {
		t.Errorf("statInRoot missing = %+v, want error output", out)
	}
	if _, out := openAndReadNonBlocking(root, "missing.go", "missing.go"); out == nil || !strings.Contains(out.Content, "open") {
		t.Errorf("openAndReadNonBlocking missing = %+v", out)
	}
	if _, out := openAndReadNonBlocking(root, "bin.go", "bin.go"); out == nil || !strings.Contains(out.Content, "binary") {
		t.Errorf("openAndReadNonBlocking binary = %+v", out)
	}
	if _, out := openAndReadNonBlocking(root, "big.go", "big.go"); out == nil || !strings.Contains(out.Content, "exceeds 1 MiB") {
		t.Errorf("openAndReadNonBlocking oversized = %+v", out)
	}
	if _, out := openAndReadNonBlocking(root, "sub", "sub"); out == nil {
		t.Errorf("openAndReadNonBlocking on a directory succeeded")
	}
	if data, ok := readRegularViaRoot(root, "ok.go", 64); !ok || string(data) != "package ok" {
		t.Errorf("readRegularViaRoot(ok.go) = %q, %v", data, ok)
	}
	if _, ok := readRegularViaRoot(root, "bin.go", 64); ok {
		t.Error("readRegularViaRoot(bin.go) accepted a binary file")
	}
	for _, rel := range []string{"missing.go", "sub", "ok.go"} {
		if _, ok := readRegularViaRoot(root, rel, 4); ok {
			t.Errorf("readRegularViaRoot(%s, max 4) succeeded", rel)
		}
	}
}
