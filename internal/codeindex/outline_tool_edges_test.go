package codeindex_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestReadOutlineToolReportsMissingBinaryAndOversizedFiles(t *testing.T) {
	t.Parallel()

	ws, idx := setupTestIndexer(t, nil, nil, func(context.Context, string) string { return "follow the local rules" })
	writeRepoFile(t, ws.WorktreeRoot, "pkg/one.go", "package pkg\n\nfunc One() {}\n")
	writeRepoFile(t, ws.WorktreeRoot, "empty/.env", "SECRET=value\n")
	writeRepoFile(t, ws.WorktreeRoot, "bin/generated.go", "package bin\x00tail\n")
	writeRepoFile(t, ws.WorktreeRoot, "big/huge.go", strings.Repeat("package big\n", 1<<17))
	for i := range 41 {
		writeRepoFile(t, ws.WorktreeRoot, fmt.Sprintf("many/f%02d.go", i), "package many\n")
	}
	tl := readOutlineTool(t, idx)

	out := runOutline(t, tl, "missing.go")
	if !out.IsError || !strings.Contains(out.Content, "stat missing.go") {
		t.Fatalf("missing file outline = %+v", out)
	}
	out = runOutline(t, tl, "bin/generated.go")
	if !out.IsError || !strings.Contains(out.Content, "binary") {
		t.Fatalf("binary file outline = %+v", out)
	}
	out = runOutline(t, tl, "big/huge.go")
	if !out.IsError || !strings.Contains(out.Content, "exceeds 1 MiB") {
		t.Fatalf("huge file outline = %+v", out)
	}
	out = runOutline(t, tl, "empty")
	if out.IsError || !strings.Contains(out.Content, "no indexable source files") {
		t.Fatalf("directory with only ignored files = %+v", out)
	}
	out = runOutline(t, tl, "pkg")
	if out.IsError || !strings.Contains(out.Content, "1 file") || !strings.Contains(out.Content, "One") {
		t.Fatalf("single-file directory outline = %+v", out)
	}
	out = runOutline(t, tl, "many")
	if out.IsError || !strings.Contains(out.Content, "more files omitted") {
		t.Fatalf("capped directory outline = %+v", out)
	}
	entry := runOutline(t, tl, "pkg/one.go")
	if entry.IsError || !strings.Contains(entry.Content, "func One") || !strings.Contains(entry.Content, "subdir_rules") ||
		!strings.Contains(entry.Content, "follow the local rules") {
		t.Fatalf("file outline = %+v", entry)
	}
}

func TestIndexToolRiskAndArgumentRefusals(t *testing.T) {
	t.Parallel()

	ws, idx := setupTestIndexer(t, nil, nil, nil)
	writeRepoFile(t, ws.WorktreeRoot, "main.go", "package main\n\nfunc main() {}\n")
	list, err := codeindex.NewProvider(idx, nil).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range list {
		switch tl.Spec().Name {
		case "read_outline":
			if risk, label := tl.Risk(mustRawJSON(t, map[string]any{"path": " main.go "})); label != "read_outline main.go" || fmt.Sprint(risk) != "read_only" {
				t.Errorf("read_outline Risk = %v, %q", risk, label)
			}
			if out, err := tl.Execute(context.Background(), []byte(`{bad`)); err != nil || !out.IsError {
				t.Errorf("read_outline bad args = %+v, %v", out, err)
			}
			if out, err := tl.Execute(context.Background(), mustRawJSON(t, map[string]any{"path": ""})); err != nil || !out.IsError || !strings.Contains(out.Content, "path is required") {
				t.Errorf("read_outline empty path = %+v, %v", out, err)
			}
		case "semantic_search":
			long := strings.Repeat("word ", 40)
			if _, label := tl.Risk(mustRawJSON(t, map[string]any{"query": long})); !strings.HasSuffix(label, "...") {
				t.Errorf("long semantic_search label = %q", label)
			}
			if out, err := tl.Execute(context.Background(), mustRawJSON(t, map[string]any{"query": "  "})); err != nil || !out.IsError || !strings.Contains(out.Content, "query is required") {
				t.Errorf("semantic_search empty query = %+v, %v", out, err)
			}
			if out, err := tl.Execute(context.Background(), []byte(`{bad`)); err != nil || !out.IsError {
				t.Errorf("semantic_search bad args = %+v, %v", out, err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := tl.Execute(ctx, mustRawJSON(t, map[string]any{"query": "main"})); !errors.Is(err, context.Canceled) {
				t.Errorf("semantic_search canceled = %v, want context.Canceled", err)
			}
		}
	}
}
