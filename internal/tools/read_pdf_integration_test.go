//go:build integration

package tools_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// pdfWith is a PDF with one page for each text.
func pdfWith(pages ...string) string {
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"}
	var kids []string
	for _, text := range pages {
		n := len(objects) + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", n))
		draw := "BT /F1 12 Tf 20 100 Td (" + text + ") Tj ET"
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Contents %d 0 R /Resources << /Font << /F1 3 0 R >> >> >>", n+1),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(draw), draw))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids))
	var b, xref strings.Builder
	b.WriteString("%PDF-1.4\n")
	for i, o := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	at := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n%strailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref.String(), len(objects)+1, at)
	return b.String()
}

func TestIntegrationReadFileRunsPDFToTextInTheSandbox(t *testing.T) {
	ws, _, reg, _ := setupSandboxedBackgroundRegistry(t)
	read := func(name, content string) tools.CallOutput {
		if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return readFile(t, reg, map[string]any{"path": name})
	}

	t.Run("installed", func(t *testing.T) {
		if _, err := exec.LookPath("pdftotext"); err != nil {
			t.Skip("pdftotext not found in PATH")
		}
		out := read("two.pdf", pdfWith("Hello from page one", "And page two"))
		for _, want := range []string{"[page 1]", "Hello from page one", "[page 2]", "And page two"} {
			if out.IsError || !strings.Contains(out.Content, want) {
				t.Errorf("read_file said %q, want %q", out.Content, want)
			}
		}
		if out := readFile(t, reg, map[string]any{"path": "two.pdf", "start_line": 4}); !strings.Contains(out.Content, ")\n[page 2]\n4\t") || strings.Contains(out.Content, "page one") {
			t.Errorf("the second page alone: %q", out.Content)
		}
		if exp := reg.ExpandMentions(t.Context(), "sum up @two.pdf"); !strings.Contains(exp.Prompt, "And page two") || len(exp.Notices) != 1 || exp.Notices[0].Refused {
			t.Errorf("@two.pdf: %+v", exp)
		}
		if out := read("cut.pdf", pdfWith("Hello")[:60]); !out.IsError || !strings.Contains(out.Content, "this PDF cannot be read") {
			t.Errorf("a cut PDF: %+v", out)
		}
	})
	t.Run("missing", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if out := read("two.pdf", pdfWith("Hello")); !out.IsError || !strings.Contains(out.Content, "comes with poppler") {
			t.Errorf("without pdftotext: %+v", out)
		}
	})
}
