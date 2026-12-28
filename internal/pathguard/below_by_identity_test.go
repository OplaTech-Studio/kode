package pathguard_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

func TestBelowByIdentityFollowsSymlinkedDirectories(t *testing.T) {
	t.Parallel()

	base := evalTemp(t)
	wt := filepath.Join(base, "wt")
	mkdir(t, filepath.Join(wt, "sub"))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(wt, alias); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(wt)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		dir    os.FileInfo
		path   string
		want   string
		wantOK bool
	}{
		{"under a symlinked spelling", info, filepath.Join(alias, "sub", "new.txt"), filepath.Join("sub", "new.txt"), true},
		{"directly under the symlink", info, filepath.Join(alias, "pattern-*.go"), "pattern-*.go", true},
		{"missing descendant still reported", info, filepath.Join(wt, "not", "created", "yet"), filepath.Join("not", "created", "yet"), true},
		{"other tree", info, filepath.Join(base, "elsewhere", "x"), "", false},
		{"relative path is refused", info, "sub/x", "", false},
		{"nil directory is refused", nil, filepath.Join(wt, "sub", "x"), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel, ok := pathguard.BelowByIdentity(tt.dir, tt.path)
			if rel != tt.want || ok != tt.wantOK {
				t.Fatalf("BelowByIdentity(%q) = (%q, %v), want (%q, %v)", tt.path, rel, ok, tt.want, tt.wantOK)
			}
		})
	}
}
