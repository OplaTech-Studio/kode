package config_test

import (
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestPackageDirsFollowTheEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want []string
	}{
		"nothing set":      {nil, []string{"/home/a/go/pkg/mod", "/home/a/.cargo/registry"}},
		"places of theirs": {map[string]string{"GOPATH": "/work/go:/old/go", "CARGO_HOME": "/work/cargo"}, []string{"/work/go/pkg/mod", "/work/cargo/registry"}},
		"the cache itself": {map[string]string{"GOPATH": "/work/go", "GOMODCACHE": "/cache/mod"}, []string{"/cache/mod", "/home/a/.cargo/registry"}},
		"a relative one":   {map[string]string{"GOMODCACHE": "mod"}, []string{"/home/a/.cargo/registry"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, set := range []string{"GOPATH", "GOMODCACHE", "CARGO_HOME"} {
				t.Setenv(set, tc.env[set])
			}
			if got := config.PackageDirs("/home/a"); !slices.Equal(got, tc.want) {
				t.Errorf("PackageDirs = %q, want %q", got, tc.want)
			}
		})
	}
}
