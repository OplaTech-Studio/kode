package textutil

import (
	"regexp"
	"sync"
)

// LazyRegexp is compiled when it is first used. A process starts with the patterns
// of all packages and needs few of them, and compiling them took most of the time
// that kode needs to start.
type LazyRegexp struct {
	Get func() *regexp.Regexp
}

// Lazily is regexp.MustCompile on first use.
func Lazily(pattern string) *LazyRegexp {
	return &LazyRegexp{sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(pattern) })}
}
