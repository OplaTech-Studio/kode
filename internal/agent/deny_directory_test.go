package agent_test

import (
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A read rule that matches a directory covers everything below it, as a
// .gitignore rule does.
func TestReadRuleMatchingADirectoryCoversItsFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rule, path string
		denied     bool
	}{
		{"**/secrets/", "a/secrets/db.txt", true},
		{"**/secrets/", "a/secrets/b/db.txt", true},
		{"**/secrets", "secrets/db.txt", true},
		{"**/secrets", "a/b/secrets/c/db.txt", true},
		{"sec*", "secrets/db.txt", true},
		{"sec*", "a/secrets/b/db.txt", true},
		{"conf/*/private", "conf/a/private/key", true},
		{"conf/*/private", "conf/a/private/b/key", true},
		{"Read(**/secrets)", "a/secrets/db.txt", true},
		{".env", ".env", true},
		{".env", "apps/web/.env", true},
		{".env", "apps/web/.env.example", false},
		{".env", "apps/web/env", false},
		{"secrets/", "apps/web/secrets/db.txt", true},
		{"secrets", "apps/web/secrets", true},
		{"[slug]", "app/[slug]/page.tsx", true},
		{"./.env", ".env", true},
		{"./.env", "apps/web/.env", false},
		{"./*.pem", "certs/a.pem", true},
		{"**/[slug]/key.ts", "app/[slug]/key.ts", true},
		{"**/secrets/", "secretsX/a", false},
		{"secrets/", "docs/secret.md", false},
		{"conf/*/private", "conf/a/public/key", false},
	} {
		root := t.TempDir()
		perms := config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{tc.rule}}
		if tc.rule == "Read(**/secrets)" {
			perms = config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{tc.rule}}
		}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell:  "zsh",
			Config: perms, WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		dec, _ := auth.CheckRead(tc.path)
		if got := dec == agent.DecisionDeny; got != tc.denied {
			t.Errorf("rule %q, path %q: denied = %v, want %v", tc.rule, tc.path, got, tc.denied)
		}
	}
}
