package tools

import (
	"context"
	"path/filepath"
	"regexp"
)

// The sandbox closes the parts of .git that make git run programs: whoever uses git
// there later, outside the sandbox, would run what a command has chosen.
var (
	// gitInit matches a command that makes a repository, with the name of its branch,
	// if any, and nothing else that is out of the ordinary.
	gitInit = regexp.MustCompile(`(?:^|[;&|(\n])\s*git\s+init(?:\s+(?:-q|--quiet|\.|(?:-b\s+|--initial-branch[= ])(\w[\w./-]*)))*\s*(?:$|[;&|)\n>]|\d>)`)
	// gitRefused is what git prints when it may not write there, with the directory
	// when it names that in full, as git init does.
	gitRefused = regexp.MustCompile(`(?i)(/[^\n]*?)?\.git\b[^\n]*(?:operation not permitted|permission denied|read-only file system)`)
)

const gitConfigNote = "[Your commands cannot change the config or the hooks of git, which count outside your sandbox, too. " +
	"For a single command, git -c name=value does it. For more, ask the user to send the command as their own, on a line that starts with \"!\".]"

// explainGit tells what to do about the closed parts of .git, given what the command
// has printed. A repository that it could not make in the worktree, kode makes itself,
// without anything in it that the command has chosen but the name of the branch.
func (s *sharedFSState) explainGit(ctx context.Context, command, printed string) string {
	made, refused := gitInit.FindStringSubmatch(command), gitRefused.FindStringSubmatch(printed)
	if made == nil || refused == nil || refused[1] == "" || s.initRepo == nil {
		return gitConfigNote
	}
	if dir, ok := s.fileName(refused[1]); !ok || dir != "." {
		return gitConfigNote
	}
	if _, err := s.wsRoot.Stat(filepath.Join(".git", "HEAD")); err == nil {
		return "[This is a git repository already. Go on without git init.]"
	}
	if err := s.initRepo(ctx, made[1]); err != nil {
		return "[Your commands cannot make a repository, and kode could not either: " + err.Error() + "]"
	}
	return "[Your commands cannot make a repository, so kode has made it: it is there now, and .git/info/exclude keeps files with keys and passwords out of it. Go on without git init.]"
}
