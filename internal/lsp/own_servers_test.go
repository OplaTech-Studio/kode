package lsp_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
)

func TestServersOfTheUsersChoice(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.LSP.Servers = map[string]config.LSPServerConfig{
		"c": {
			Command: "clangd", Args: []string{"--log=error"}, Extensions: []string{".c", ".h"},
			ProjectFiles: []string{"compile_commands.json"}, InitOptions: map[string]any{"fallbackFlags": []any{"-Wall"}},
		},
		"go":    {Command: "/opt/gopls-next", Extensions: []string{".go"}},
		"stubs": {Command: "stubserver", Extensions: []string{".pyi"}, LanguageID: "python"},
	}
	var mu sync.Mutex
	var started []lsp.ServerSpec
	var fakes []*fakeLSPServer
	approver := &fakeLSPApprover{canAnswer: true, answer: true}
	env := newLSPTestEnv(t, lspEnvOptions{cfg: &cfg, approver: approver,
		lookPath: func(bin string) (string, error) {
			if strings.HasPrefix(bin, "/") {
				return bin, nil
			}
			return fakeLookPath(bin)
		},
		starter: func(ctx context.Context, spec lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
			srv, tr := startFakeServerWith(t, ctx, fakeOpts{})
			mu.Lock()
			defer mu.Unlock()
			started, fakes = append(started, spec), append(fakes, srv)
			return tr, nil
		},
	})

	for _, tt := range []struct{ file, binary, languageID string }{
		{"a.c", "/usr/local/bin/clangd", "c"},
		{"a.go", "/opt/gopls-next", "go"},
		{"a.pyi", "/usr/local/bin/stubserver", "python"},
		{"a.py", "/usr/local/bin/pyright-langserver", "python"},
	} {
		out := env.postEdit(t, t.Context(), tt.file, "undefinedIdent\n")
		if !strings.Contains(out, "undefined: undefinedIdent") {
			t.Errorf("%s: no diagnostics: %q", tt.file, out)
		}
		spec := started[len(started)-1]
		if spec.BinaryPath != tt.binary || spec.LanguageID != tt.languageID {
			t.Errorf("%s started %s as %q, want %s as %q", tt.file, spec.BinaryPath, spec.LanguageID, tt.binary, tt.languageID)
		}
	}
	if n := approver.calls.Load(); n != 1 {
		t.Errorf("asked for trust %d times, want once for the project", n)
	}
	if !slices.Equal(started[0].Args, []string{"--log=error"}) {
		t.Errorf("args = %q", started[0].Args)
	}
	fakes[0].mu.Lock()
	if got := string(fakes[0].initOptions); got != `{"fallbackFlags":["-Wall"]}` {
		t.Errorf("initializationOptions = %s", got)
	}
	fakes[0].mu.Unlock()

	var languages []string
	for _, st := range env.mgr.Status() {
		languages = append(languages, st.Language)
	}
	if want := []string{"c", "go", "stubs", "typescript", "python", "rust"}; !slices.Equal(languages, want) {
		t.Errorf("/lsp lists %q, want %q", languages, want)
	}

	// A change to one of its project files is news for the server.
	env.writeFile(t, "compile_commands.json", "[]")
	env.postEdit(t, t.Context(), "a.c", "int x;\n")
	waitFor(t, "the change of compile_commands.json to reach the server", func() bool {
		return slices.ContainsFunc(fakes[0].eventsCopy(), func(ev string) bool { return strings.Contains(ev, "compile_commands.json") })
	})
}

func TestServersOfTheUsersChoiceNeedATrustedProject(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.LSP.Servers = map[string]config.LSPServerConfig{"go": {Command: "gopls", Extensions: []string{".go"}}}
	env := newLSPTestEnv(t, lspEnvOptions{cfg: &cfg})
	if out := env.postEdit(t, t.Context(), "a.go", "undefinedIdent\n"); out != "" || env.spawns.Load() != 0 {
		t.Fatalf("a server of the user's started in an untrusted project: %q", out)
	}
}

// Agents write to added directories, and the repository to the checkout that a
// task worktree belongs to, so no server is taken from either.
func TestNoServerIsTakenFromTheOtherDirectoriesOfAProject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	server := filepath.Join(dir, "bin", "gopls")
	if err := errors.Join(os.Mkdir(filepath.Dir(server), 0o700), os.WriteFile(server, []byte("#!/bin/sh\n"), 0o700)); err != nil {
		t.Fatal(err)
	}
	withAdded := newLSPWorkspace(t)
	withAdded.AddedDirs = []string{dir}
	for name, tc := range map[string]struct {
		opts lspEnvOptions
		want int32
	}{
		"main checkout": {lspEnvOptions{mainWorktree: dir}, 0},
		"added":         {lspEnvOptions{ws: &withAdded}, 0},
		"elsewhere":     {lspEnvOptions{}, 1},
	} {
		tc.opts.lookPath = func(string) (string, error) { return server, nil }
		env := newLSPTestEnv(t, tc.opts)
		if _, _, err := env.mgr.PostEditDiagnostics(t.Context(), "main.go", "package main\n"); err != nil {
			t.Fatal(err)
		}
		if n := env.spawns.Load(); n != tc.want {
			t.Errorf("%s: %d servers started, want %d", name, n, tc.want)
		}
	}
}
