package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandsGetASofficeThatConvertsWhereLibreOfficeIs(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		installed []string
		gets      bool
	}{
		"LibreOffice and Python":           {[]string{"soffice", "python3"}, true},
		"LibreOffice under its other name": {[]string{"libreoffice", "python3"}, true},
		"no Python that could run it":      {[]string{"soffice"}, false},
		"no LibreOffice":                   {[]string{"python3"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			path := filepath.Join(base, "usr")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, program := range tc.installed {
				if err := os.WriteFile(filepath.Join(path, program), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env, dir, err := withOffice([]string{"HOME=/h", "PATH=/nowhere:" + path}, filepath.Join(base, "t", "sandbox"))
			if err != nil {
				t.Fatal(err)
			}
			if got := dir != "" && env[1] == "PATH="+dir+":/nowhere:"+path; got != tc.gets || !tc.gets && env[1] != "PATH=/nowhere:"+path {
				t.Errorf("dir %q, environment %q", dir, env)
			}
			for _, program := range []string{"soffice", "libreoffice"} {
				script, err := os.ReadFile(filepath.Join(base, "t", "bin", program))
				if got := err == nil && strings.HasPrefix(string(script), "#!/usr/bin/env python3\n"); got != tc.gets {
					t.Errorf("a %s that converts is there: %v, want %v", program, got, tc.gets)
				}
			}
		})
	}
}
