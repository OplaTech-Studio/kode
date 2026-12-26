package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// TestFilesOfCommentsOnlyCountAsEmpty: a user who comments out all of a file
// they edit by hand can still start kode, with what an empty file would give.
func TestFilesOfCommentsOnlyCountAsEmpty(t *testing.T) {
	t.Parallel()
	const note = "# nothing set here yet\n"
	want, err := loadWith(t, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, global, project string }{
		{"the user's config", note, ""},
		{"the project's config", "", note},
	} {
		got, err := loadWith(t, tc.global, tc.project)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got.Models, want.Models) || !reflect.DeepEqual(got.Permissions, want.Permissions) || !reflect.DeepEqual(got.Providers, want.Providers) {
			t.Errorf("%s: a file of comments changed the settings", tc.name)
		}
	}

	path := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(path, []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := config.LoadProjectPermissions(path); err != nil || !reflect.DeepEqual(got, config.PermissionsConfig{}) {
		t.Errorf("project permissions = %+v, %v; want no rules", got, err)
	}
}
