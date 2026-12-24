package tools_test

import (
	"context"
	"strings"
	"testing"
)

// A rule typed with composed letters covers a directory the disk holds
// decomposed, as one from an older Mac or a zip is.
func TestSearchToolsHonorDenyRulesForDecomposedNames(t *testing.T) {
	t.Parallel()
	const composed, decomposed = "b\u00ed-m\u1eadt", "bi\u0301-ma\u0323\u0302t"
	env := newSearchEnv(t, []string{composed + "/"}, nil)
	env.write(t, decomposed+"/k.txt", "TOKEN=nfd-secret\n")
	env.write(t, "ok.txt", "TOKEN=tok-visible\n")

	for _, tc := range []struct {
		tool, leak string
		args       map[string]any
	}{
		{"grep", "nfd-secret", map[string]any{"pattern": "TOKEN"}},
		{"grep", "nfd-secret", map[string]any{"pattern": "TOKEN", "path": decomposed}},
		{"glob", "/k.txt", map[string]any{"pattern": "**/*.txt"}},
		{"read_file", "nfd-secret", map[string]any{"path": decomposed + "/k.txt"}},
	} {
		out := env.run(context.Background(), t, tc.tool, tc.args)
		if strings.Contains(out.Content, tc.leak) {
			t.Errorf("%s %v returned denied content:\n%s", tc.tool, tc.args, out.Content)
		}
	}
}
