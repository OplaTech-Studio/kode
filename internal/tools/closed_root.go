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

// installs are the everyday commands that make something directly in the root, and take it
// empty when it is there already. They begin in the root and need the file before.
var installs = []struct {
	command   *regexp.Regexp
	before    string
	dir, file string
}{
	{regexp.MustCompile(`^npm\s+(?:i|install|add)\b`), "package.json", "node_modules", "package-lock.json"},
	{regexp.MustCompile(`^npm\s+ci\b`), "package-lock.json", "node_modules", ""},
	{regexp.MustCompile(`^go\s+(?:get|mod\s+tidy)\b`), "go.mod", "", "go.sum"},
}

var (
	venvInRoot = regexp.MustCompile(`^python3?\s+-m\s+venv\s+(?:--[\w-]+\s+)*([\w.][\w.-]*)\s*(?:$|[;&|\n])`)
	elsewhere  = regexp.MustCompile(`\s(?:-g|--global|--prefix|-C)\b`)
)

// neededInRoot are the directory and the file, if any, that an install is about to make there.
func (s *sharedFSState) neededInRoot(command string) (dir, file string) {
	if venv := venvInRoot.FindStringSubmatch(command); venv != nil {
		return venv[1], ""
	}
	for _, i := range installs {
		if _, err := s.wsRoot.Stat(i.before); err == nil && i.command.MatchString(command) && !elsewhere.MatchString(command) {
			return i.dir, i.file
		}
	}
	return "", ""
}

// makeInRoot makes the directories and the files that command, which has been allowed,
// is about to make directly in the root of the project, but for what the rules keep from auth:
// the command could write to that as soon as it is there. What an install has left empty is
// for tidy to take away again.
func (s *sharedFSState) makeInRoot(auth *agent.Authorizer, command string) (tidy func()) {
	dirs, files := agent.NamesInRoot(command, s.ws.WorktreeRoot)
	dir, file := s.neededInRoot(command)
	closed := func(name string) bool {
		decision, _ := auth.CheckRead(name)
		why, refusal := auth.CheckHomeEdit(name)
		return name == "" || strings.EqualFold(name, ".git") || decision == agent.DecisionDeny || auth.DeniesBelow(name) || why+refusal != ""
	}
	var mine []string
	for _, name := range append(dirs, dir) {
		if !closed(name) && s.wsRoot.Mkdir(name, 0o755) == nil && name == dir { // when it fails, the command does too and says why
			mine = append(mine, name)
		}
	}
	for _, name := range append(files, file) {
		if closed(name) {
			continue
		}
		f, err := s.wsRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			continue
		}
		if _ = f.Close(); name == file {
			mine = append(mine, name)
		}
	}
	return func() {
		for _, name := range mine {
			if info, err := s.wsRoot.Lstat(name); err == nil && (info.IsDir() || info.Size() == 0) {
				_ = s.wsRoot.Remove(name) // a directory with something in it stays
			}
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
		if !notAllowed.MatchString(line) || offlineFailure().MatchString(line) {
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
