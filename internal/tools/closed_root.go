package tools

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// On a system where kode may not mount, the sandbox lets no command create anything
// directly in the root of the project, see sandbox.Status.Gap.

const closedRootKey = "\x00root"

// closedRootNote comes with the first command and with each that failed for this reason.
// A model that did not know wrote a program of 700 lines twice.
const closedRootNote = "[On this system the programs that you run cannot create or remove anything directly in the root of the project, only below the directories that are there; " +
	"\"mkdir -p\" and \">\" can at the start of a command. Make what else has to be there with write_file first, such as node_modules/.keep or an empty go.sum, and take files away with delete_file or move_file; an empty folder stays.]"

// firstTime reports whether the agent of ctx has not been told yet what key stands for.
func firstTime(ctx context.Context, key string) bool {
	told := agent.DeliveredRulesFromContext(ctx)
	return told != nil && len(told.Claim([]string{key})) > 0
}

// makeInRoot makes the directories and the files that command, which has been allowed,
// is about to make directly in the root of the project.
func (s *sharedFSState) makeInRoot(command string) {
	dirs, files := agent.NamesInRoot(command, s.ws.WorktreeRoot)
	for _, name := range dirs {
		_ = s.wsRoot.Mkdir(name, 0o755) // when it fails, the command does too and says why
	}
	for _, name := range files {
		f, err := s.wsRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
		}
	}
}

// place of what was refused, in a line that says so; a relative path is none.
var refusedPlace = regexp.MustCompile(`(?:^|[\s'"(=` + "`" + `])(/[^\n:'"` + "`" + `]+)`)

// refusedInRoot reports whether output tells of a file directly in root that could not be
// made. The exit code does not tell it when the command ends in "| tail". With unsure, what
// was refused without a word about where counts too, unless something else was named.
func refusedInRoot(output, root string, unsure bool) bool {
	nameless, elsewhere := false, false
	for line := range strings.SplitSeq(output, "\n") {
		if !notAllowed.MatchString(line) || offlineFailure.MatchString(line) {
			continue
		}
		place := refusedPlace.FindStringSubmatch(line)
		switch {
		case place == nil:
			nameless = true
		case filepath.Dir(filepath.Clean(place[1])) == root:
			return true
		default:
			elsewhere = true
		}
	}
	return unsure && nameless && !elsewhere
}
