//go:build integration

package desktop

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// startWindow builds the window of the contract tests as an app of its own and starts it.
func startWindow(t *testing.T) (name string) {
	t.Helper()
	if _, err := exec.LookPath("swiftc"); err != nil {
		t.Skip("swiftc is not installed, so there is no window to work in")
	}
	dir := filepath.Join(t.TempDir(), "kode contract.app", "Contents")
	program := filepath.Join(dir, "MacOS", "window")
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	info := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>test.kode.contract</string><key>CFBundleExecutable</key><string>window</string><key>CFBundlePackageType</key><string>APPL</string><key>LSUIElement</key><true/></dict></plist>`
	if err := os.WriteFile(filepath.Join(dir, "Info.plist"), []byte(info), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "swiftc", "-o", program, "testdata/window.swift").CombinedOutput(); err != nil {
		t.Fatalf("build the window: %v\n%s", err, out)
	}
	cmd := exec.CommandContext(t.Context(), program)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return "kode contract"
}
