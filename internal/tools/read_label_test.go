package tools_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestAReadInTheTemporaryDirectoryHasAShortLabel(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) { /* as it is */ })
	for path, want := range map[string]string{
		filepath.Join(env.ws.SandboxTmpDir, "a", "b.diff"): "read_file $TMPDIR/a/b.diff",
		"internal/a.go": "read_file internal/a.go",
	} {
		args, _ := json.Marshal(map[string]string{"path": path})
		if _, label := reg.Risk("read_file", args); label != want {
			t.Errorf("%s is shown as %q", path, label)
		}
	}
}
