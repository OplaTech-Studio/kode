package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// namedPath matches an absolute path in what a program prints about it.
var namedPath = regexp.MustCompile(`/[^\n:'"` + "`" + `]+`)

const closedOutsideNote = "[Your commands can write only in the workspace and in $TMPDIR, also after the user has said yes, and no other way of yours leads there. " +
	"Leave the file in the workspace, and end your answer, in the language of the user, with the one line that they can send to put it there, such as: ! cp report.pdf ~/Downloads/ , and that kode --add-dir ~/Downloads lets you do it from the next start on.]"

// What the user reads under a command that the sandbox stopped. The model has the longer
// note, but it may keep silent, and then only the words of the shell stood there.
const (
	sendItYourself     = " · to run it yourself, send ! and the command"
	closedOutsideShown = "kode: stopped by the sandbox" + sendItYourself
	hiddenSignInShown  = "kode: it cannot see your sign-ins" + sendItYourself
	yesDoesNotHelp     = "; the sandbox lets no command write there, also after a yes: to do it yourself, send ! and the command"
)

// refusedOutside reports whether output tells of a file in a place of the user, such as
// their home or a disk that they have plugged in, that could not be written because the
// sandbox keeps commands in the workspace. What the sandbox hides from being read is
// something else, and so is what the system itself refuses the user.
func (s *sharedFSState) refusedOutside(output string, policy *sandbox.Policy) bool {
	if s.ws.UserHomeDir == "" {
		return false
	}
	within := func(p string) func(string) bool {
		return func(dir string) bool { _, ok := pathguard.LexicalRel(dir, p); return ok }
	}
	for line := range strings.SplitSeq(output, "\n") {
		p := filepath.Clean(namedPath.FindString(line))
		if !refusedAccess.MatchString(line) || !within(p)(s.ws.UserHomeDir) && !ownedByUser(filepath.Dir(p)) || slices.ContainsFunc(policy.DenyReadPaths, within(p)) || within(p)(policy.ProjectTmpDir) {
			continue
		}
		if _, ours := s.fileName(p); !ours {
			return true
		}
	}
	return false
}

// ownedByUser reports whether dir, or what there is of it, belongs to the user.
func ownedByUser(dir string) bool {
	for ; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			owner, ok := info.Sys().(*syscall.Stat_t)
			return ok && int(owner.Uid) == os.Getuid()
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}
