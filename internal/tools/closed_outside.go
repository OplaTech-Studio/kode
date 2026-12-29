package tools

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// namedPath matches an absolute path in what a program prints about it.
var namedPath = regexp.MustCompile(`/[^\n:'"` + "`" + `]+`)

const closedOutsideNote = "[Your commands can write only in the workspace and in $TMPDIR, also after the user has said yes, and no other way of yours leads there. " +
	"Leave the file in the workspace, and end your answer, in the language of the user, with the one line that they can send to put it there, such as: ! cp report.pdf ~/Downloads/ , and that kode --add-dir ~/Downloads lets you do it from the next start on.]"

// refusedOutside reports whether output tells of a file below the user's home that could
// not be written because the sandbox keeps commands in the workspace. What the sandbox
// hides from being read is something else.
func (s *sharedFSState) refusedOutside(output string, policy *sandbox.Policy) bool {
	if s.ws.UserHomeDir == "" {
		return false
	}
	within := func(p string) func(string) bool {
		return func(dir string) bool { _, ok := pathguard.LexicalRel(dir, p); return ok }
	}
	for line := range strings.SplitSeq(output, "\n") {
		p := filepath.Clean(namedPath.FindString(line))
		if !refusedAccess.MatchString(line) || !within(p)(s.ws.UserHomeDir) || slices.ContainsFunc(policy.DenyReadPaths, within(p)) || within(p)(policy.ProjectTmpDir) {
			continue
		}
		if _, ours := s.fileName(p); !ours {
			return true
		}
	}
	return false
}
