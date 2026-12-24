package teamwork

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Access is what an agent may touch. A pattern is a path relative to the
// repository root, with slashes, and covers everything below it; "*" and "?"
// match within one part of a path and "**" spans parts.
//
// Patterns are compared with paths as text. Where a path really lands, through
// links for example, is for the tool layer to find out first, with
// internal/pathguard.
type Access struct {
	// Owned is what the agent may write. An agent that owns nothing is
	// read-only.
	Owned []string
	// Forbidden may be neither read nor written.
	Forbidden []string
	// Frozen may be read but not written, whoever owns it.
	Frozen  []string
	Network bool
}

// Forbids reports a file that may not even be read. Letter case is ignored,
// because on macOS two spellings can be one file.
func (a Access) Forbids(file string) bool { return coveredByAny(a.Forbidden, file) }

// MayWrite returns why file may not be written, or nil.
func (a Access) MayWrite(file string) error {
	switch {
	case pathProblem(file) != "":
		return errors.New(file + " " + pathProblem(file))
	case a.Forbids(file):
		return fmt.Errorf("%s is a forbidden path of the specification", file)
	case coveredByAny(a.Frozen, file):
		return fmt.Errorf("%s declares dependencies, which the specification does not allow to change", file)
	case !slices.ContainsFunc(a.Owned, func(p string) bool { return textutil.CoversPath(p, file) }):
		return fmt.Errorf("%s is outside of the owned paths (%s)", file, strings.Join(a.Owned, ", "))
	}
	return nil
}

// dependencyFiles are where projects declare the libraries they use.
var dependencyFiles = []string{
	"**/go.mod", "**/go.sum", "**/go.work", "**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json",
	"**/yarn.lock", "**/pnpm-lock.yaml", "**/bun.lock*", "**/deno.json*", "**/deno.lock", "**/Cargo.toml", "**/Cargo.lock",
	"**/requirements*.txt", "**/pyproject.toml", "**/poetry.lock", "**/uv.lock", "**/Pipfile*", "**/Gemfile*",
	"**/composer.json", "**/composer.lock", "**/pom.xml", "**/build.gradle*", "**/Package.swift", "**/Package.resolved",
	"**/*.csproj",
}

func coveredByAny(patterns []string, file string) bool {
	file = strings.ToLower(file)
	return slices.ContainsFunc(patterns, func(p string) bool { return textutil.CoversPath(strings.ToLower(p), file) })
}

// pathProblem says why p is no path or pattern inside the repository, or "".
func pathProblem(p string) string {
	switch {
	case p == "" || strings.TrimSpace(p) != p:
		return "is empty or has spaces around it"
	case strings.Contains(p, `\`):
		return "must have / between directories"
	case !filepath.IsLocal(p) || path.Clean(p) != p:
		return "must be a plain path relative to the repository root"
	}
	for _, segment := range textutil.PathSegments(p) {
		if strings.EqualFold(segment, ".git") {
			return "is git's own data"
		}
	}
	return ""
}

// overlap reports whether some file can be covered by both patterns. It may
// say yes for two patterns that share none, never no for two that do.
func overlap(a, b string) bool {
	x, y := textutil.PathSegments(strings.ToLower(a)), textutil.PathSegments(strings.ToLower(b))
	// meets[i][j] answers for the rest of x from i and of y from j. A pattern
	// that has ended covers everything below.
	meets := make([][]bool, len(x)+1)
	for i := len(x); i >= 0; i-- {
		meets[i] = make([]bool, len(y)+1)
		for j := len(y); j >= 0; j-- {
			switch {
			case i == len(x) || j == len(y):
				meets[i][j] = true
			case x[i] == "**" || y[j] == "**":
				meets[i][j] = meets[i+1][j] || meets[i][j+1]
			default:
				meets[i][j] = segmentsMeet(x[i], y[j]) && meets[i+1][j+1]
			}
		}
	}
	return meets[0][0]
}

// segmentsMeet reports whether one name can match both. Of two patterns only
// the fixed text at their ends is compared.
func segmentsMeet(a, b string) bool {
	const meta = "*?[]"
	switch aFixed, bFixed := !strings.ContainsAny(a, meta), !strings.ContainsAny(b, meta); {
	case aFixed && bFixed:
		return a == b
	case aFixed:
		return textutil.CoversPath(b, a)
	case bFixed:
		return textutil.CoversPath(a, b)
	}
	startA, startB := a[:strings.IndexAny(a, meta)], b[:strings.IndexAny(b, meta)]
	endA, endB := a[strings.LastIndexAny(a, meta)+1:], b[strings.LastIndexAny(b, meta)+1:]
	return (strings.HasPrefix(startA, startB) || strings.HasPrefix(startB, startA)) &&
		(strings.HasSuffix(endA, endB) || strings.HasSuffix(endB, endA))
}

// tidyPaths writes model-made paths the way pathProblem wants them.
func tidyPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p = strings.TrimSpace(p); p != "" {
			p = path.Clean(p)
		}
		out = append(out, p)
	}
	return out
}

var (
	lineSuffix = regexp.MustCompile(`(?::\d+)+:?$`)
	namedPath  = regexp.MustCompile(`[\w@.-]+(?:/[\w@.-]+)+`)
)

// tidyFile makes "./a/b.go:12" the path a/b.go.
func tidyFile(file string) string {
	if file = strings.TrimSpace(file); file == "" {
		return ""
	}
	return path.Clean(lineSuffix.ReplaceAllString(file, ""))
}
