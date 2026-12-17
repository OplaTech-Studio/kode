package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultHookTimeout      = 15 * time.Second
	maxReformatSnippetLines = 80
)

type hookRunOutcome struct {
	ranNames []string
	notices  []string
}

type hookExecutor struct {
	state *sharedFSState

	mu               sync.Mutex
	declinedDigest   string
	nonTTYWarnedOnce bool
}

func newHookExecutor(st *sharedFSState) *hookExecutor {
	return &hookExecutor{state: st}
}

// RunPostEdit executes matching global hooks (trusted) and project hooks (trusted + sandboxed)
// while the caller holds the per-path write lock.
func (h *hookExecutor) RunPostEdit(ctx context.Context, relPath string) (hookRunOutcome, error) {
	var outcome hookRunOutcome

	globalMatched := filterMatchingHooks(h.state.cfg.Hooks.PostEdit, relPath)
	for _, item := range globalMatched {
		name, notice, err := h.executeSingleHook(ctx, item, relPath, false)
		if err != nil {
			return outcome, err
		}
		if name != "" {
			outcome.ranNames = append(outcome.ranNames, name)
		}
		if notice != "" {
			outcome.notices = append(outcome.notices, notice)
		}
	}

	projectAll := h.state.cfg.ProjectHooks.PostEdit
	projectMatched := filterMatchingHooks(projectAll, relPath)
	if len(projectMatched) == 0 {
		return outcome, nil
	}

	canRunProject, skipNotice, err := h.ensureProjectHooksTrusted(ctx, projectAll)
	if err != nil {
		return outcome, err
	}
	if !canRunProject {
		if skipNotice != "" {
			outcome.notices = append(outcome.notices, skipNotice)
		}
		return outcome, nil
	}

	if !h.state.sandboxStatus.Available {
		outcome.notices = append(outcome.notices, "project post-edit hooks skipped (OS sandbox unavailable on this host)")
		return outcome, nil
	}

	for _, item := range projectMatched {
		name, notice, runErr := h.executeSingleHook(ctx, item, relPath, true)
		if runErr != nil {
			return outcome, runErr
		}
		if name != "" {
			outcome.ranNames = append(outcome.ranNames, name)
		}
		if notice != "" {
			outcome.notices = append(outcome.notices, notice)
		}
	}
	return outcome, nil
}

func (h *hookExecutor) ensureProjectHooksTrusted(ctx context.Context, allProjectHooks []config.PostEditHook) (bool, string, error) {
	trusted, trustNotice := checkSavedHookTrust(h.state.ws.TrustFilePath, allProjectHooks)
	if trustNotice != "" {
		return false, trustNotice, nil
	}
	if trusted {
		return true, "", nil
	}

	digest := config.HooksDigest(allProjectHooks)

	h.mu.Lock()
	if h.declinedDigest == digest {
		h.mu.Unlock()
		return false, "", nil
	}
	if h.state.approver == nil || !h.state.approver.CanAnswer() {
		warn := ""
		if !h.nonTTYWarnedOnce {
			h.nonTTYWarnedOnce = true
			warn = "project .kode.yaml post-edit hooks skipped (untrusted workspace in non-interactive mode)"
		}
		h.mu.Unlock()
		return false, warn, nil
	}
	h.mu.Unlock()

	descriptions := make([]string, 0, len(allProjectHooks))
	for _, item := range allProjectHooks {
		label := item.Name
		if label == "" {
			label = item.Command[0]
		}
		descriptions = append(descriptions, fmt.Sprintf("%s (%s): %s", label, item.Glob, strings.Join(item.Command, " ")))
	}

	approved, promptErr := h.state.approver.ApproveProjectHooks(ctx, ui.ProjectHooksPrompt{
		WorktreeRoot: h.state.ws.WorktreeRoot,
		Hooks:        descriptions,
	})
	if promptErr != nil {
		return false, "", promptErr
	}
	if !approved {
		h.mu.Lock()
		h.declinedDigest = digest
		h.mu.Unlock()
		return false, "project post-edit hooks skipped (folder trust declined)", nil
	}

	if saveNotice := persistHookTrust(h.state.ws.TrustFilePath, allProjectHooks); saveNotice != "" {
		return false, saveNotice, nil
	}
	return true, "", nil
}

func checkSavedHookTrust(trustFilePath string, hooks []config.PostEditHook) (bool, string) {
	trusted, err := config.IsProjectHooksTrusted(trustFilePath, hooks)
	if err != nil {
		return false, fmt.Sprintf("project hooks skipped (trust check error: %v)", err)
	}
	return trusted, ""
}

func persistHookTrust(trustFilePath string, hooks []config.PostEditHook) string {
	if err := config.SaveProjectHooksTrust(trustFilePath, hooks); err != nil {
		return fmt.Sprintf("project hooks skipped (failed to save trust.yaml: %v)", err)
	}
	return ""
}

func (h *hookExecutor) executeSingleHook(
	ctx context.Context,
	item config.PostEditHook,
	relPath string,
	forceSandbox bool,
) (hookName string, notice string, err error) {
	if len(item.Command) == 0 {
		return "", "", nil
	}
	label := strings.TrimSpace(item.Name)
	if label == "" {
		label = filepath.Base(item.Command[0])
	}

	argv, expandErr := expandHookCommand(item.Command, relPath)
	if expandErr != nil {
		return "", fmt.Sprintf("hook %s refused: %v", label, expandErr), nil
	}
	timeout := item.Timeout.Std()
	if timeout <= 0 {
		timeout = defaultHookTimeout
	}

	hookCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := withChildTmpDir(config.ChildEnv(h.state.cfg), h.state.ws.SandboxTmpDir)
	spec := procgroup.Spec{
		Path: argv[0],
		Args: argv[1:],
		Dir:  h.state.ws.WorktreeRoot,
		Env:  env,
	}

	var policy *sandbox.Policy
	if forceSandbox {
		p := sandbox.DefaultPolicy(h.state.ws, false)
		policy = &p
	}

	ranLabel, hookNotice := runHookProcess(hookCtx, h.state.runner, spec, policy, label)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", "", ctxErr
	}
	return ranLabel, hookNotice, nil
}

func runHookProcess(
	hookCtx context.Context,
	runner CommandRunner,
	spec procgroup.Spec,
	policy *sandbox.Policy,
	label string,
) (hookName string, notice string) {
	res, err := runner(hookCtx, spec, policy)
	if err != nil {
		return "", fmt.Sprintf("hook %s failed: %v", label, err)
	}
	if res.ExitCode != 0 {
		errText := strings.TrimSpace(string(res.Stderr))
		if errText == "" {
			errText = strings.TrimSpace(string(res.Stdout))
		}
		if len(errText) > 300 {
			errText = errText[:300] + "..."
		}
		if errText != "" {
			return label, fmt.Sprintf("hook %s exited with code %d: %s", label, res.ExitCode, errText)
		}
		return label, fmt.Sprintf("hook %s exited with code %d", label, res.ExitCode)
	}
	return label, ""
}

func filterMatchingHooks(hooks []config.PostEditHook, relPath string) []config.PostEditHook {
	if len(hooks) == 0 {
		return nil
	}
	slashRel := filepath.ToSlash(filepath.Clean(relPath))
	base := filepath.Base(slashRel)
	matched := make([]config.PostEditHook, 0, len(hooks))
	for _, item := range hooks {
		okBase, _ := filepath.Match(item.Glob, base)
		okRel, _ := filepath.Match(item.Glob, slashRel)
		if okBase || okRel {
			matched = append(matched, item)
		}
	}
	return matched
}

// expandHookCommand substitutes the file for every argument that is exactly
// {file} (or appends it when there is none). It refuses an argument that embeds
// {file}, which config validation already rejects, as defense in depth.
func expandHookCommand(cmd []string, relPath string) ([]string, error) {
	if err := config.CheckHookCommand(cmd); err != nil {
		return nil, err
	}
	safeFile := filepath.Clean(relPath)
	if strings.HasPrefix(safeFile, "-") {
		safeFile = "." + string(filepath.Separator) + safeFile
	}

	replaced := false
	argv := make([]string, 0, len(cmd)+1)
	for _, token := range cmd {
		if token == config.HookFilePlaceholder {
			replaced = true
			token = safeFile
		}
		argv = append(argv, token)
	}
	if !replaced {
		argv = append(argv, safeFile)
	}
	return argv, nil
}

func withChildTmpDir(baseEnv []string, tmpDir string) []string {
	if strings.TrimSpace(tmpDir) == "" {
		return baseEnv
	}
	_ = os.MkdirAll(tmpDir, 0o700)
	out := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		if strings.HasPrefix(kv, "TMPDIR=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "TMPDIR="+tmpDir)
	return out
}

// extractReformattedRegion computes a numbered line window around the region of B
// that changed relative to A when a post-edit formatter rewrote the file.
func extractReformattedRegion(contentA, contentB string) string {
	linesA := splitNormalizedLines(contentA)
	linesB := splitNormalizedLines(contentB)
	if len(linesB) == 0 {
		return "  (file is now empty)"
	}

	prefix := 0
	for prefix < len(linesA) && prefix < len(linesB) && linesA[prefix] == linesB[prefix] {
		prefix++
	}

	endA := len(linesA)
	endB := len(linesB)
	for endA > prefix && endB > prefix && linesA[endA-1] == linesB[endB-1] {
		endA--
		endB--
	}

	startLine := max(1, prefix+1-3)
	endLine := min(len(linesB), max(prefix+1, endB)+3)
	if endLine-startLine+1 > maxReformatSnippetLines {
		endLine = startLine + maxReformatSnippetLines - 1
	}

	var b strings.Builder
	for lineNo := startLine; lineNo <= endLine; lineNo++ {
		if lineNo > startLine {
			b.WriteByte('\n')
		}
		_, _ = fmt.Fprintf(&b, "%6d\t%s", lineNo, linesB[lineNo-1])
	}
	if endLine < len(linesB) {
		_, _ = fmt.Fprintf(&b, "\n... (lines %d-%d of %d shown)", startLine, endLine, len(linesB))
	}
	return b.String()
}

func splitNormalizedLines(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}
