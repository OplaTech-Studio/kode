package config_test

import (
	"strings"
	"testing"
)

func TestLanguageServersOfTheUsersChoice(t *testing.T) {
	t.Parallel()
	const clangd = `
lsp:
  servers:
    c:
      command: clangd
      args: [--log=error]
      extensions: [.c, .h]
      project_files: [compile_commands.json]
      init_options: {fallbackFlags: [-Wall], nested: {on: true}}
`
	cfg, err := loadWith(t, clangd, "")
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.LSP.Servers["c"]; !cfg.LSP.Enabled || s.Command != "clangd" || len(s.Extensions) != 2 || len(s.InitOptions) != 2 {
		t.Errorf("lsp = %+v", cfg.LSP)
	}
	if cfg, err := loadWith(t, "", clangd); err == nil {
		t.Errorf("a project's .kode.yaml named a program to run: %+v", cfg.LSP)
	}

	for _, tc := range []struct{ name, servers, want string }{
		{"no command", "c: {extensions: [.c]}", "lsp.servers.c.command is required"},
		{"no extension", "c: {command: clangd}", "lsp.servers.c.extensions is required"},
		{"an extension without its dot", "c: {command: clangd, extensions: [c]}", `must look like ".c"`},
		{"an extension in capitals", "c: {command: clangd, extensions: [.C]}", "in lower case"},
		{"a file name as extension", "c: {command: clangd, extensions: [a.c]}", `must look like ".c"`},
		{"an extension given twice", "a: {command: x, extensions: [.c]}, b: {command: y, extensions: [.c]}", `".c" already belongs to a`},
		{"options JSON cannot hold", "c: {command: x, extensions: [.c], init_options: {a: .nan}}", "lsp.servers.c.init_options"},
		{"a misspelled field", "c: {comand: x, extensions: [.c]}", "comand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := loadWith(t, "lsp:\n  servers: {"+tc.servers+"}\n", "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
