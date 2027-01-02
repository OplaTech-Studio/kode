package tools

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// namedPath matches an absolute path in what a program prints about it.
var namedPath = regexp.MustCompile(`/[^\n:'"` + "`" + `]+`)

const closedOutsideNote = "[Your commands can write only in the workspace and in $TMPDIR. To write anywhere else, " + runItOutside + " " +
	"When the user does not allow it, or nobody is there, leave the file in the workspace, and end your answer, in the language of the user, with the one line that they can send to put it there, such as: ! cp report.pdf ~/Downloads/ , and that kode --add-dir ~/Downloads lets you do it from the next start on.]"

// closedHomeNote is for what programs keep in hidden places of the home directory, without
// which many do nothing at all. That no file of the user has to go there is for the model to
// see.
const closedHomeNote = "[Your commands can write only in the workspace and in $TMPDIR. A program that only wants to keep files of its own in the home directory can have another one: " +
	"put HOME=$TMPDIR in front of the command, for Java JAVA_TOOL_OPTIONS=\"$JAVA_TOOL_OPTIONS -Duser.home='$TMPDIR'\". It does not find there what the user has set for it, and the user does not get what it writes there. When it has to be this place, " + runItOutside + "]"

const closedTmpNote = "[/tmp is closed to your commands: $TMPDIR is the place for their temporary files. Where a program has /tmp written in it, have it take $TMPDIR, or a folder of the workspace.]"

// noSharedMemory matches what programs print that may not write in /dev/shm, where the C
// library keeps semaphores and shared memory. Python names neither the place nor what it was for.
var noSharedMemory = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:SemLock\(|\bsem_open\b|\bshm_open\b|/dev/shm)(?:[^\n]*\n){0,8}[^\n]*(?:permission denied|not permitted|\bEACCES\b|\bEPERM\b)|` +
		`(?:permission denied|not permitted)[^\n]*(?:/dev/shm|/psm_)`)
})

const noSharedMemoryNote = "[Semaphores or shared memory with a name are closed to your commands on this system. Python's multiprocessing (Pool, Queue, ProcessPoolExecutor) needs them, " +
	"and so does what uses it, such as flake8, n_jobs of scikit-learn or the workers of a DataLoader. Have it work in one process or with threads: flake8 -j1, n_jobs=1, num_workers=0, " +
	"multiprocessing.dummy, ThreadPoolExecutor. Where it has to be processes, " + runItOutside + "]"

// noRoot matches what sudo prints in the sandbox of Linux, where nothing gets more rights than it
// began with. It goes on about a container, of which the user has none.
var noRoot = regexp.MustCompile(`"no new privileges" flag is set`)

const noRootNote = "[Nothing gets the rights of root in your sandbox, so sudo cannot work here, and no setting changes that. Do it without, in the workspace, or give the user the line to send, beginning with \"!\".]"

// pipRefused matches what pip prints that may not write where the Python of the user has its
// packages.
var pipRefused = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)could not install packages due to an \w+: [^\n]*(?:permission denied|not permitted)`)
})

const pipRefusedNote = "[Your commands cannot install packages for the Python of the user. Make a virtual environment in the workspace, once: python3 -m venv --system-site-packages .venv ; " +
	"then use .venv/bin/pip and .venv/bin/python. What the user has installed is found there, too.]"

// What the user reads under a command that the sandbox stopped. The model has the longer
// note, but it may keep silent, and then only the words of the shell stood there.
const (
	sendItYourself     = " · to run it yourself, send ! and the command"
	closedOutsideShown = "kode: stopped by the sandbox" + sendItYourself
	hiddenSignInShown  = "kode: it cannot see your sign-ins" + sendItYourself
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
	if agent.HiddenFrom(s.ws.UserHomeDir, dir) || strings.Contains(strings.ToLower(dir)+"/", ".app/") {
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

// refusedOutside is what helps when output tells of a file in a place of the user, such as
// their home or a disk that they have plugged in, that could not be written because the
// sandbox keeps commands in the workspace, else "". What the sandbox hides from being read is
// something else, and so is what the system itself refuses the user.
func (s *sharedFSState) refusedOutside(output, command string, policy *sandbox.Policy) (note string) {
	if policy == nil || s.ws.UserHomeDir == "" {
		return ""
	}
	within := func(p string) func(string) bool {
		return func(dir string) bool { _, ok := pathguard.LexicalRel(dir, p); return ok }
	}
	from := s.ws.WorktreeRoot
	if dir := cdFirst.FindStringSubmatch(command); dir != nil {
		from = filepath.Join(from, dir[1])
	}
	looks := 20 // of an output that is full of refusals the first tell enough
	for line := range strings.SplitSeq(output, "\n") {
		if refusedAccess.MatchString(line) && looks > 0 {
			if looks--; s.leadsOut(from, line, policy.DenyReadPaths) {
				return closedOutsideNote
			}
		}
		p := filepath.Clean(namedPath.FindString(line))
		rel, inHome := pathguard.LexicalRel(s.ws.UserHomeDir, p)
		if !refusedAccess.MatchString(line) || !inHome && !ownedByUser(filepath.Dir(p)) || slices.ContainsFunc(policy.DenyReadPaths, within(p)) || within(p)(policy.ProjectTmpDir) {
			continue
		}
		switch _, ours := s.fileName(p); {
		case ours:
		case inHome && (strings.HasPrefix(rel, ".") || strings.HasPrefix(rel, "Library/")):
			return closedHomeNote
		default:
			return closedOutsideNote
		}
	}
	return ""
}

// cdFirst is the directory that a command goes to first, where that is a plain relative one.
var cdFirst = regexp.MustCompile(`^cd\s+(\w[\w./@+-]*)\s*(?:&&|;|\n)`)

// leadsOut reports whether line names a file, as seen from the directory from, that is not in
// the workspace: through a link, as to a folder with data on another disk, or through "..". What
// is hidden has another reason.
func (s *sharedFSState) leadsOut(from, line string, hidden []string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" \t'\"`:,()=", r) }), func(name string) bool {
		if filepath.IsAbs(name) || !strings.Contains(name, "/") {
			return false
		}
		dir, err := filepath.EvalSymlinks(filepath.Join(from, filepath.Dir(name)))
		return err == nil && !s.agentWrites(dir) &&
			!slices.ContainsFunc(hidden, func(h string) bool { return pathguard.LexicallyWithin(h, filepath.Join(dir, filepath.Base(name))) })
	})
}

// refusedTmp reports whether output tells of a file in the temporary directory of the system,
// which the sandbox closes, that could not be written.
func (s *sharedFSState) refusedTmp(output string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		place := refusedPlace.FindStringSubmatch(line)
		if place == nil {
			continue
		}
		p := filepath.Clean(place[1])
		if !refusedAccess.MatchString(line) || !slices.ContainsFunc([]string{"/tmp", "/var/tmp", "/private/tmp"}, func(dir string) bool { return pathguard.LexicallyWithin(dir, p) }) {
			continue
		}
		if _, ours := s.fileName(p); !ours && !pathguard.LexicallyWithin(s.ws.UserHomeDir, p) {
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
