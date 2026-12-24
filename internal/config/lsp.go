package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// LSPConfig controls language servers. It comes only from the global config: a
// project .kode.yaml cannot set it, because it names programs to run.
type LSPConfig struct {
	// Enabled (default true) lets kode start language servers on demand.
	Enabled bool `yaml:"enabled"`
	// Servers adds language servers under the name of their language. One named
	// like a built-in language (go, typescript, python, rust) replaces it.
	Servers map[string]LSPServerConfig `yaml:"servers,omitempty"`
}

// LSPServerConfig is a language server of the user's choice. It speaks LSP on
// stdin and stdout and starts only in projects the user trusts.
type LSPServerConfig struct {
	Command string   `yaml:"command"`
	Args    []string `yaml:"args,omitempty"`
	// Extensions are the files it serves, such as ".c"; they leave the built-in
	// server that had them.
	Extensions []string `yaml:"extensions"`
	// ProjectFiles are the names of other files whose content it depends on.
	ProjectFiles []string `yaml:"project_files,omitempty"`
	// LanguageID is the LSP name of the language when it is not the entry's.
	LanguageID string `yaml:"language_id,omitempty"`
	// InitOptions is sent as initializationOptions.
	InitOptions map[string]any `yaml:"init_options,omitempty"`
}

func (l LSPConfig) validate() []error {
	var errs []error
	owner := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(l.Servers)) {
		s, field := l.Servers[name], "lsp.servers."+name
		if strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Errorf("%s: name the language", field))
		}
		if strings.TrimSpace(s.Command) == "" {
			errs = append(errs, fmt.Errorf("%s.command is required", field))
		}
		if len(s.Extensions) == 0 {
			errs = append(errs, fmt.Errorf("%s.extensions is required", field))
		}
		for i, ext := range s.Extensions {
			if len(ext) < 2 || ext[0] != '.' || strings.ContainsAny(ext[1:], "./\\") || ext != strings.ToLower(ext) {
				errs = append(errs, fmt.Errorf("%s.extensions[%d] %q must look like \".c\", in lower case", field, i, ext))
			}
			if other := owner[ext]; other != "" {
				errs = append(errs, fmt.Errorf("%s.extensions[%d] %q already belongs to %s", field, i, ext, other))
			}
			owner[ext] = name
		}
		if _, err := json.Marshal(s.InitOptions); err != nil {
			errs = append(errs, fmt.Errorf("%s.init_options: %w", field, err))
		}
	}
	return errs
}
