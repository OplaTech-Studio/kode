package tools

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// namedPath matches an absolute path in what a program prints about it.
var namedPath = regexp.MustCompile(`/[^\n:'"` + "`" + `]+`)

const closedOutsideNote = "[Your commands can write only in the workspace and in $TMPDIR, and no other way of yours leads out. The one exception is a plain cp of single files, without wildcards, " +
	"into Downloads, Documents, Desktop, Pictures, Music or Movies that the user is asked about and says yes to. " +
	"Leave the file in the workspace, and end your answer, in the language of the user, with the one line that they can send to put it there, such as: ! cp report.pdf ~/Downloads/ , and that kode --add-dir ~/Downloads lets you do it from the next start on.]"

// What the user reads under a command that the sandbox stopped. The model has the longer
// note, but it may keep silent, and then only the words of the shell stood there.
const (
	sendItYourself     = " · to run it yourself, send ! and the command"
	closedOutsideShown = "kode: stopped by the sandbox" + sendItYourself
	hiddenSignInShown  = "kode: it cannot see your sign-ins" + sendItYourself
	yesDoesNotHelp     = "; the sandbox lets no command write there, also after a yes: to do it yourself, send ! and the command"
)

// openable are the folders of the user's home that a yes can open, with what is below them:
// the places for documents. Everywhere else a file may be a setting, a key or a program.
var openable = []string{"Downloads", "Documents", "Desktop", "Pictures", "Music", "Movies", "Videos"}

// folderFor is the folder that the yes of a person opens to command, for the reason why it
// is asked about, or "". It is asked for again after the yes: a folder can be swapped for a
// link while the question is open.
func (s *sharedFSState) folderFor(ctx context.Context, auth *agent.Authorizer, command, reason string) string {
	place, home := s.fromHome(agent.CopiesTo(command, reason)), s.ws.UserHomeDir
	if home == "" || !filepath.IsAbs(place) || strings.HasPrefix(filepath.Base(place), ".") {
		return ""
	}
	if info, err := os.Stat(place); err != nil || !info.IsDir() {
		place = filepath.Dir(place)
	}
	dir, err := filepath.EvalSymlinks(place)
	if err != nil || !ownedByUser(dir) || !slices.ContainsFunc(openable, func(name string) bool { return holds(filepath.Join(home, name), dir) }) {
		return ""
	}
	if s.runsByItself(dir) {
		return ""
	}
	denied, err := auth.DeniedPlaces(ctx)
	if verdict, _ := auth.CheckRead(dir); err != nil || verdict == agent.DecisionDeny {
		return ""
	}
	for _, closed := range append(denied, s.sandboxPolicy(false).DenyReadPaths...) {
		if holds(closed, dir) || holds(dir, closed) {
			return ""
		}
	}
	return dir
}

// holds reports whether inner is the directory outer or below it, under any spelling.
func holds(outer, inner string) bool {
	info, err := os.Stat(outer)
	_, below := pathguard.BelowByIdentity(info, filepath.Join(inner, "file"))
	return err == nil && below
}

// runsByItself reports whether dir, though among documents, holds what programs run or read
// at their start: a repository, an app, a directory of commands, or files that a hidden link
// in the home leads to, such as ~/.zshrc.
func (s *sharedFSState) runsByItself(dir string) bool {
	if strings.Contains(dir, "/.") || strings.Contains(strings.ToLower(dir)+"/", ".app/") {
		return true
	}
	has := func(name string) bool { _, err := os.Lstat(name); return err == nil }
	for in := dir; in != filepath.Dir(in); in = filepath.Dir(in) {
		if has(filepath.Join(in, ".git")) || has(filepath.Join(in, "HEAD")) && has(filepath.Join(in, "hooks")) {
			return true
		}
	}
	for _, commands := range filepath.SplitList(sandbox.EnvValue(childEnv(s.cfg, s.ws), "PATH")) {
		if holds(commands, dir) || holds(dir, commands) {
			return true
		}
	}
	entries, err := os.ReadDir(s.ws.UserHomeDir)
	return err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		if !strings.HasPrefix(e.Name(), ".") || e.Type()&os.ModeSymlink == 0 {
			return false
		}
		target, err := filepath.EvalSymlinks(filepath.Join(s.ws.UserHomeDir, e.Name()))
		return err == nil && (holds(dir, filepath.Dir(target)) || holds(target, dir))
	})
}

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
