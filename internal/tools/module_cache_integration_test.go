//go:build integration

package tools_test

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A module that the user has never downloaded can be added in the sandbox, which
// lets nobody write to the user's module cache: the project gets its own.
func TestIntegrationANewModuleIsAddedInTheSandbox(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	if !status.Available {
		t.Fatalf("no OS sandbox: %+v", status)
	}
	proxy, goPath := t.TempDir(), t.TempDir()
	const module, version = "example.com/greet", "v1.0.0"
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for name, text := range map[string]string{
		"go.mod": "module " + module + "\n\ngo 1.21\n", "greet.go": "package greet\n\nconst Text = \"it works\"\n",
	} {
		w, err := zw.Create(module + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	at := module + "/@v/"
	writeWorktreeFile(t, proxy, at+"list", version+"\n")
	writeWorktreeFile(t, proxy, at+version+".info", `{"Version":"`+version+`"}`)
	writeWorktreeFile(t, proxy, at+version+".mod", "module "+module+"\n\ngo 1.21\n")
	writeWorktreeFile(t, proxy, at+version+".zip", archive.String())
	for name, value := range map[string]string{
		"GOPROXY": "file://" + proxy, "GOPATH": goPath, "GOMODCACHE": "", "GOENV": "off", "GONOSUMDB": "*", "GOFLAGS": "", "GOPRIVATE": "", "GONOPROXY": "",
	} {
		t.Setenv(name, value)
	}

	env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.SandboxStatus, o.SelfExecutable = status, self })
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "go.mod", "module app\n\ngo 1.21\n")
	writeWorktreeFile(t, root, "go.sum", "") // not every Linux lets a command create it
	writeWorktreeFile(t, root, "main.go", "package main\n\nimport \""+module+"\"\n\nfunc main() { println(greet.Text) }\n")
	t.Cleanup(func() { // the go command closes the directories of modules for writing
		_ = filepath.WalkDir(env.ws.SandboxTmpDir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	run := func() tools.CallOutput {
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "go mod tidy && go run ."}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := run(); !out.IsError || !strings.Contains(out.Content, "a cache of its own from now on") {
		t.Fatalf("the first run: %+v", out)
	}
	if out := run(); out.IsError || !strings.Contains(out.Content, "it works") {
		t.Errorf("the second run: %+v", out)
	}
	if left, err := os.ReadDir(goPath); err != nil || len(left) > 0 {
		t.Errorf("the user's own cache was written to: %v %v", left, err)
	}
}
