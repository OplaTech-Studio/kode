package main

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// newAgentEditorRunner opens a custom sub-agent Markdown file in $VISUAL or
// $EDITOR via procgroup.RunAttached while pausing raw mode / fullscreen cleanly.
// When no editor is configured or the session is non-interactive, it returns a
// clean fallback notice without failing.
func newAgentEditorRunner(
	a *app,
	prompter *ui.Prompter,
	runTerminal terminalRunner,
	editorOverride []string,
) func(ctx context.Context, path string) (opened bool, notice string, err error) {
	return func(ctx context.Context, path string) (bool, string, error) {
		short := ui.TermSafe(ui.ShortenPath(path, a.Workspace.UserHomeDir, 0))
		if prompter == nil || !prompter.CanAnswer() {
			return false, "editor not opened (non-interactive terminal); edit " + short + " directly", nil
		}
		argv := editorOverride
		if len(argv) == 0 {
			argv = config.ConfiguredEditor()
		}
		if len(argv) == 0 {
			return false, "$EDITOR is not set — edit " + short + " directly", nil
		}
		bin, _ := exec.LookPath(argv[0])
		if bin == "" {
			return false, fmt.Sprintf("editor %q not found in PATH — edit %s directly", ui.TermSafe(argv[0]), short), nil
		}
		if runTerminal == nil {
			runTerminal = runOnTerminal
		}

		var exitCode int
		err := prompter.HandOverTerminal(ctx, func() error {
			var runErr error
			exitCode, runErr = runTerminal(ctx, procgroup.Spec{
				Path: bin,
				Args: append(slices.Clone(argv[1:]), path),
				Dir:  a.Workspace.WorktreeRoot,
				Env:  config.ChildEnv(a.Config),
			})
			return runErr
		})
		if err != nil {
			return false, "", err
		}
		base := ui.TermSafe(filepath.Base(bin))
		if exitCode != 0 {
			return true, fmt.Sprintf("%s exited with status %d", base, exitCode), nil
		}
		return true, "edited in " + base, nil
	}
}
