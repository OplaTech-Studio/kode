package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	t.Parallel()

	vcs := func(rev string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: rev}}
	}
	tests := []struct {
		name            string
		ver, rev, built string
		info            *debug.BuildInfo
		want            versionInfo
		wantLine        string
	}{
		{
			name: "link-time values win over build info",
			ver:  "v0.2.0", rev: "abcdef0123456789", built: "2026-12-17T00:00:00Z",
			info:     &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}, Settings: vcs("0000000000")},
			want:     versionInfo{Version: "v0.2.0", Commit: "abcdef0", Date: "2026-12-17T00:00:00Z"},
			wantLine: "kode v0.2.0 (commit abcdef0, built 2026-12-17T00:00:00Z)",
		},
		{
			name:     "go install reports the module version",
			info:     &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}},
			want:     versionInfo{Version: "v0.1.0"},
			wantLine: "kode v0.1.0",
		},
		{
			name:     "plain go build in a checkout uses the vcs revision",
			info:     &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: vcs("1234567890abcdef")},
			want:     versionInfo{Version: "dev", Commit: "1234567"},
			wantLine: "kode dev (commit 1234567)",
		},
		{
			name:     "no build info at all",
			want:     versionInfo{Version: "dev"},
			wantLine: "kode dev",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveVersion(tt.ver, tt.rev, tt.built, tt.info)
			if got != tt.want {
				t.Fatalf("resolveVersion = %+v, want %+v", got, tt.want)
			}
			if line := got.String(); line != tt.wantLine {
				t.Errorf("String() = %q, want %q", line, tt.wantLine)
			}
		})
	}
}

func TestTheBannerHasNoCommitInItsVersion(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]string{
		"v0.1.1": "v0.1.1", "v0.1.1-15-g4b32c323": "v0.1.1-15", "v0.1.1-15-g4b32c323-dirty": "v0.1.1-15-dirty", "dev": "dev", "v1.0.0-gamma": "v1.0.0-gamma",
	} {
		if got := (versionInfo{Version: version}).short(); got != want {
			t.Errorf("%s: %s, want %s", version, got, want)
		}
	}
}
