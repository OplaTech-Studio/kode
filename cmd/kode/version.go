package main

import (
	"regexp"
	"runtime/debug"
	"strings"
)

// Set at link time, for example:
//
//	go build -ldflags "-X main.version=v0.1.0 -X main.commit=1a2b3c4 -X main.date=2026-12-17T00:00:00Z"
//
// Empty values fall back to the build info the Go toolchain embeds, so
// `go install github.com/OplaTech-Studio/kode/cmd/kode@v0.1.0` still reports v0.1.0.
var (
	version string
	commit  string
	date    string
)

// versionInfo identifies the running build.
type versionInfo struct {
	Version string // release tag or module version; "dev" when unknown
	Commit  string // short VCS revision, empty when unknown
	Date    string // build date, empty when unknown
}

func currentVersion() versionInfo {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(version, commit, date, info)
}

// resolveVersion prefers the link-time values and fills the gaps from the
// toolchain build info (module version for `go install`, vcs.revision for a
// plain `go build` inside a checkout).
func resolveVersion(ver, rev, built string, info *debug.BuildInfo) versionInfo {
	if info != nil {
		if ver == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			ver = info.Main.Version
		}
		if rev == "" {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" {
					rev = s.Value
				}
			}
		}
	}
	if ver == "" {
		ver = "dev"
	}
	const shortRev = 7
	if len(rev) > shortRev {
		rev = rev[:shortRev]
	}
	return versionInfo{Version: ver, Commit: rev, Date: built}
}

// short is the version for the banner: without the commit that git describe adds, which
// --version tells.
func (v versionInfo) short() string { return describedCommit.ReplaceAllString(v.Version, "") }

var describedCommit = regexp.MustCompile(`-g[0-9a-f]{7,}`)

// String is the `kode --version` line, e.g.
// "kode v0.1.0 (commit 1a2b3c4, built 2026-12-17T00:00:00Z)".
func (v versionInfo) String() string {
	var extra []string
	if v.Commit != "" {
		extra = append(extra, "commit "+v.Commit)
	}
	if v.Date != "" {
		extra = append(extra, "built "+v.Date)
	}
	if len(extra) == 0 {
		return "kode " + v.Version
	}
	return "kode " + v.Version + " (" + strings.Join(extra, ", ") + ")"
}
