package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// GitStatus is the branch and the number of changed files of a worktree.
type GitStatus struct {
	Branch  string
	Changed int
}

// handleCwd is /cwd: the session's working directory (fixed for the session:
// the workspace root and the frozen prompt depend on it), the worktree when
// it differs, the git branch and changes, and the project with its memory
// sync. /cwd copy puts the absolute cwd on the clipboard.
func (r *Router) handleCwd(ctx context.Context, args string) (string, error) {
	ws := r.opts.Workspace
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "":
	case "copy":
		if r.opts.CopyText == nil {
			return "", errors.New("copying needs a terminal")
		}
		if _, err := r.opts.CopyText(ws.CWD); err != nil {
			return "", fmt.Errorf("copy %s: %w", r.shortPath(ws.CWD), err)
		}
		return "copied " + ui.TermSafe(ws.CWD), nil
	default:
		return "", errors.New("usage: /cwd or /cwd copy")
	}

	var b strings.Builder
	row := func(label, value string) { _, _ = fmt.Fprintf(&b, "%-9s %s\n", label, value) }
	row("cwd", r.shortPath(ws.CWD))
	if ws.WorktreeRoot != "" && ws.WorktreeRoot != ws.CWD {
		row("worktree", r.shortPath(ws.WorktreeRoot))
	}
	for _, dir := range ws.AddedDirs {
		row("added", ui.TermSafe(r.shortPath(dir)))
	}
	if r.opts.GitStatus != nil {
		st, ok, err := r.opts.GitStatus(ctx)
		switch {
		case err != nil:
			row("git", "unavailable ("+ui.TermSafe(err.Error())+")")
		case ok:
			row("git", ui.TermSafe(st.Branch)+" · "+changedFiles(st.Changed))
		}
	}
	row("project", ui.TermSafe(ws.RepoID)+" · memory: "+r.memoryLink(ctx))
	return strings.TrimRight(b.String(), "\n"), nil
}

func changedFiles(n int) string {
	if n == 0 {
		return "clean"
	}
	return fmt.Sprintf("%d changed %s", n, textutil.Plural(n, "file", "files"))
}

// memoryLink is "local only", or the remote_repo_key and whether this
// checkout trusts it. It reads local files only.
func (r *Router) memoryLink(ctx context.Context) string {
	if r.opts.Config.Remote.Mode != "sync" {
		return "local only"
	}
	key := ""
	if r.opts.MemoryKey != nil {
		key = r.opts.MemoryKey(ctx)
	}
	if key == "" {
		return "sync (no remote_repo_key)"
	}
	state := "not trusted"
	if t, ok, _ := r.remoteTrust(); ok && t.Trusted && t.Key == key {
		state = "trusted"
	}
	return ui.TermSafe(key) + " (" + state + ")"
}
