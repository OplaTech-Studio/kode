package codeindex_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// Ordinary code that mentions a password or a token keeps its identifiers in
// the local index, or semantic_search cannot find names that exist.
func TestLocalIndexKeepsIdentifiersNearSecretSoundingNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, file, src, keep string }{
		{"list of field names", "a.go", "package a\n\nvar hidden = []string{\n\t\"id\",\n\t\"password\",\n\t\"emailVerifiedAt\",\n}\n", "emailVerifiedAt"},
		{"python guard", "b.py", "def f(password):\n    if not password:\n        raise_missing_credential()\n", "raise_missing_credential"},
		{"field type", "c.ts", "export const fields = [\n  'password',\n  'labelResetHint',\n];\n", "labelResetHint"},
		{"translation file", "en.json", "{\n  \"password\": \"Password\",\n  \"forgotAccountHelp\": \"Need help?\"\n}\n", "forgotAccountHelp"},
		{"switch case", "d.go", "package d\n\nfunc f(k Kind) {\n\tswitch k {\n\tcase Kind.QuestionToken:\n\t\tparseQuestionThing()\n\t}\n}\n", "parseQuestionThing"},
		{"token kind field", "e.go", "package e\n\nvar lit = Literal{\n\tKind: token.INT,\n\tValue: formatIntValue(n),\n}\n", "formatIntValue"},
		{"placeholder in angle brackets", "setup.md", "API_KEY=<<YOUR_API_KEY>>\n\n## Next\n\nrun nightly_wombat\n", "nightly_wombat"},
		{"template parameter", "config.yml", "_authToken=<< parameters.token >>\njobs:\n  nightly_wombat:\n", "nightly_wombat"},
		{"here-document that never closes", "g.tf", "password = <<EOT\n}\n\nresource nightly_wombat {}\n", "nightly_wombat"},
		{"quoted case", "f.ts", "switch (k) {\n  case Kind.QuestionToken:\n    'questionDotToken';\n}\n", "questionDotToken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := codeindex.ParseFile(context.Background(), "", tc.file, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			var indexed strings.Builder
			for _, c := range parsed.Chunks {
				indexed.WriteString(c.Content + "\n")
			}
			if !strings.Contains(indexed.String(), tc.keep) {
				t.Errorf("%q is gone from the index:\n%s", tc.keep, indexed.String())
			}
		})
	}
}
