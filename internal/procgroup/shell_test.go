package procgroup

import (
	"errors"
	"slices"
	"testing"
)

func TestFindShellPrefersZsh(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		installed []string
		want      Shell
	}{
		{[]string{"sh", "bash", "zsh"}, Shell{"zsh", "/bin/zsh"}},
		{[]string{"sh", "bash"}, Shell{"bash", "/bin/bash"}},
		{[]string{"sh"}, Shell{"sh", "/bin/sh"}},
		{nil, Shell{Name: "zsh"}},
	} {
		got := FindShell(func(name string) (string, error) {
			if slices.Contains(tc.installed, name) {
				return "/bin/" + name, nil
			}
			return "", errors.New("not found")
		})
		if got != tc.want {
			t.Errorf("with %v: %+v, want %+v", tc.installed, got, tc.want)
		}
	}
}
