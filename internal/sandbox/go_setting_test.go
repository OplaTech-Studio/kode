package sandbox_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func TestAStoredGoSettingIsNotLost(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(file, []byte("GOPROXY=direct\nGOFLAGS=-tags=special\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for goenv, want := range map[string]string{file: "-tags=special", "off": ""} {
		if got := sandbox.GoSetting([]string{"GOENV=" + goenv}, "GOFLAGS"); got != want {
			t.Errorf("GOENV=%s: %q, want %q", goenv, got, want)
		}
	}
}
