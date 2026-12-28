//go:build integration && linux

package sandbox_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// LibreOffice itself cannot start in the sandbox. A workbook says 5 beside a formula that
// gives 3, as a program writes it that has worked the result out by itself.
func TestIntegrationLibreOfficeConvertsInTheSandbox(t *testing.T) {
	for _, program := range []string{"soffice", "python3"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Skipf("%s is not installed", program)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, tmp := filepath.Join(base, "repo"), filepath.Join(base, "home", ".kode", "t", "sandbox")
	for _, dir := range []string{filepath.Join(repo, "out"), tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	flat := `<?xml version="1.0" encoding="UTF-8"?><office:document xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
 xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0" xmlns:of="urn:oasis:names:tc:opendocument:xmlns:of:1.2"
 office:version="1.3" office:mimetype="application/vnd.oasis.opendocument.spreadsheet"><office:body><office:spreadsheet><table:table table:name="a"><table:table-row>
 <table:table-cell table:formula="of:=1+2" office:value-type="float" office:value="5"><text:p>5</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet></office:body></office:document>`
	if err := os.WriteFile(filepath.Join(repo, "a.fods"), []byte(flat), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir: filepath.Join(base, "home"), HomeDir: filepath.Join(base, "home", ".kode"), WorktreeRoot: repo, SandboxTmpDir: tmp,
	}, false)
	spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{
		Path: "sh", Args: []string{"-c", "soffice --headless --convert-to csv --outdir out a.fods"}, Dir: repo, Env: []string{"PATH=" + os.Getenv("PATH")},
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	res, err := procgroup.Run(t.Context(), spec)
	csv, _ := os.ReadFile(filepath.Join(repo, "out", "a.csv"))
	if err != nil || strings.TrimSpace(string(csv)) != "3" {
		t.Errorf("the workbook became %q, %v\n%s%s", csv, err, res.Stdout, res.Stderr)
	}
}
