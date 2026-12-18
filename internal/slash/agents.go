package slash

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// agentAlias is the singular alias of /agents.
const agentAlias = "agent"

const (
	createAgentLabel      = "+ Create a custom sub-agent..."
	trustProjectAgentsRow = "Trust project sub-agents (.kode/agents)..."
	revokeProjectTrustRow = "Revoke project sub-agents trust"
	prefixRefreshReminder = "new or edited sub-agents take effect in the next session or after /clear"
)

var agentRowKeys = []ui.PickKey{{Key: 'e', Label: "edit"}}

func (r *Router) handleAgents(ctx context.Context, args string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(args))
	if len(fields) == 0 {
		if err := r.reloadAgents(); err != nil {
			return "", err
		}
		if r.canPick() {
			return r.pickAgents(ctx)
		}
		return r.agentsListText(), nil
	}

	sub := strings.ToLower(fields[0])
	rest := fields[1:]
	switch sub {
	case "list":
		if len(rest) != 0 {
			return "", errors.New("usage: /agents list")
		}
		if err := r.reloadAgents(); err != nil {
			return "", err
		}
		return r.agentsListText(), nil
	case "show", "preview":
		name, projectOnly, err := parseAgentTargetArgs(rest, "/agents show <name> [--project]")
		if err != nil {
			return "", err
		}
		return r.showAgent(name, projectOnly)
	case "create", "new":
		name, projectScope, err := parseAgentTargetArgs(rest, "/agents create <name> [--project]")
		if err != nil {
			return "", err
		}
		return r.createAgent(ctx, name, projectScope)
	case "edit":
		name, projectOnly, err := parseAgentTargetArgs(rest, "/agents edit <name> [--project]")
		if err != nil {
			return "", err
		}
		return r.editAgent(ctx, name, projectOnly)
	case "trust":
		if len(rest) != 0 {
			return "", errors.New("usage: /agents trust")
		}
		return r.trustProjectAgents(ctx)
	case "untrust", "revoke":
		if len(rest) != 0 {
			return "", errors.New("usage: /agents untrust")
		}
		return r.untrustProjectAgents()
	default:
		if len(fields) == 1 {
			// Convenience shorthand: /agents <name> previews that agent when it exists.
			if err := r.reloadAgents(); err == nil && r.opts.Agents != nil {
				if _, ok := r.opts.Agents.Lookup(fields[0]); ok {
					return r.showAgent(fields[0], false)
				}
			}
		}
		return "", errors.New("usage: /agents [list | show <name> | create <name> [--project] | edit <name> [--project] | trust | untrust]")
	}
}

func parseAgentTargetArgs(args []string, usage string) (name string, project bool, err error) {
	for _, tok := range args {
		switch tok {
		case "--project":
			project = true
		default:
			if strings.HasPrefix(tok, "-") || name != "" {
				return "", false, errors.New("usage: " + usage)
			}
			name = tok
		}
	}
	if name == "" {
		return "", false, errors.New("usage: " + usage)
	}
	return name, project, nil
}

func (r *Router) reloadAgents() error {
	if r.opts.Agents == nil {
		return nil
	}
	return r.opts.Agents.Reload()
}

func (r *Router) currentModels() config.ModelsConfig {
	if r.opts.Models != nil {
		return r.opts.Models.ModelsSnapshot()
	}
	return r.opts.Config.Models
}

func formatAgentToolsSummary(a agent.CustomAgent) string {
	if !a.HasTools {
		return "all"
	}
	if len(a.Tools) == 0 {
		return "none"
	}
	out := make([]string, len(a.Tools))
	for i, t := range a.Tools {
		out[i] = ui.TermSafe(t)
	}
	return strings.Join(out, ",")
}

func formatAgentReadOnly(ro bool) string {
	if ro {
		return "read-only"
	}
	return "read-write"
}

func formatAgentSourceAndTrust(a agent.CustomAgent) string {
	src := ui.TermSafe(string(a.Source))
	trust := ui.TermSafe(string(a.Trust))
	if a.ShadowedBy != "" {
		return src + " · shadowed"
	}
	return src + " · " + trust
}

func (r *Router) agentsListText() string {
	var list []agent.CustomAgent
	var notices []string
	if r.opts.Agents != nil {
		list = r.opts.Agents.All()
		notices = r.opts.Agents.Notices()
	}

	var b strings.Builder
	if len(list) == 0 {
		b.WriteString("custom sub-agents: none discovered\n  user dir:    ")
		if r.opts.Workspace.HomeDir != "" {
			b.WriteString(r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, "agents")))
		} else {
			b.WriteString("~/.kode/agents")
		}
		b.WriteString("\n  project dir: .kode/agents")
	} else {
		b.WriteString("custom sub-agents:")
		for _, a := range list {
			_, _ = fmt.Fprintf(&b, "\n  %-18s  [%s]  model=%s  mode=%s  tools=%s\n    %s",
				ui.TermSafe(a.Name),
				formatAgentSourceAndTrust(a),
				ui.TermSafe(a.EffectiveModelLabel()),
				formatAgentReadOnly(a.ReadOnly),
				formatAgentToolsSummary(a),
				ui.TermSafe(a.Description),
			)
		}
	}
	for _, n := range notices {
		b.WriteString("\n  [warn] " + ui.TermSafe(n))
	}
	b.WriteString("\n(/agents show <name> · /agents create <name> [--project] · /agents edit <name> · /agents trust)")
	return b.String()
}

func (r *Router) showAgent(name string, projectOnly bool) (string, error) {
	if err := agent.ValidateAgentName(name); err != nil {
		return "", err
	}
	if err := r.reloadAgents(); err != nil {
		return "", err
	}
	if r.opts.Agents == nil {
		return "", fmt.Errorf("no custom sub-agent named %q", ui.TermSafe(name))
	}
	var found *agent.CustomAgent
	for _, item := range r.opts.Agents.All() {
		if item.Name != name {
			continue
		}
		if projectOnly && item.Source != agent.AgentSourceProject {
			continue
		}
		cp := item
		found = &cp
		break
	}
	if found == nil {
		return "", fmt.Errorf("no custom sub-agent named %q (/agents lists discovered agents)", ui.TermSafe(name))
	}
	return r.formatAgentPreview(*found), nil
}

func (r *Router) formatAgentPreview(a agent.CustomAgent) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "agent %s:", ui.TermSafe(a.Name))
	if a.Trust != agent.AgentTrustTrusted {
		b.WriteString("\n  status:      UNTRUSTED (ignored until /agents trust)")
	} else if a.ShadowedBy != "" {
		b.WriteString("\n  status:      SHADOWED by user agent " + r.shortPath(a.ShadowedBy))
	}
	_, _ = fmt.Fprintf(&b, "\n  source:      %s (%s)", ui.TermSafe(string(a.Source)), r.shortPath(a.DisplayPath))
	_, _ = fmt.Fprintf(&b, "\n  trust:       %s", ui.TermSafe(string(a.Trust)))
	_, _ = fmt.Fprintf(&b, "\n  model:       %s", ui.TermSafe(a.EffectiveModelLabel()))
	_, _ = fmt.Fprintf(&b, "\n  read_only:   %t (%s)", a.ReadOnly, formatAgentReadOnly(a.ReadOnly))
	if a.MaxSteps > 0 {
		_, _ = fmt.Fprintf(&b, "\n  max_steps:   %d", a.MaxSteps)
	} else {
		b.WriteString("\n  max_steps:   default")
	}
	_, _ = fmt.Fprintf(&b, "\n  tools:       %s", formatAgentToolsSummary(a))
	_, _ = fmt.Fprintf(&b, "\n  description: %s", ui.TermSafe(a.Description))
	b.WriteString("\n\nprompt:\n")
	b.WriteString(ui.TermSafe(a.Body))
	return b.String()
}

func (r *Router) createAgent(ctx context.Context, name string, projectScope bool) (string, error) {
	if err := agent.ValidateAgentName(name); err != nil {
		return "", err
	}

	dirPath, targetPath, err := r.prepareWritableAgentDir(name, projectScope)
	if err != nil {
		return "", err
	}

	if _, statErr := os.Lstat(targetPath); statErr == nil {
		return "", fmt.Errorf("agent %q already exists at %s; use /agents edit %s", name, r.shortPath(targetPath), name)
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", r.shortPath(targetPath), statErr)
	}

	dirRoot, err := os.OpenRoot(dirPath)
	if err != nil {
		return "", fmt.Errorf("open agents directory %s: %w", r.shortPath(dirPath), err)
	}
	defer func() { _ = dirRoot.Close() }()

	fileName := name + ".md"
	f, err := dirRoot.OpenFile(fileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", fmt.Errorf("create agent file %s: %w", r.shortPath(targetPath), err)
	}
	template := agent.RenderAgentTemplate(name)
	_, writeErr := f.WriteString(template)
	chmodErr := f.Chmod(0o600)
	closeErr := f.Close()
	if writeErr != nil || chmodErr != nil || closeErr != nil {
		_ = dirRoot.Remove(fileName)
		return "", fmt.Errorf("write agent file %s: %w", r.shortPath(targetPath), errors.Join(writeErr, chmodErr, closeErr))
	}

	return r.finishAgentEdit(ctx, "created", name, dirRoot, fileName, targetPath, projectScope)
}

func (r *Router) editAgent(ctx context.Context, name string, projectOnly bool) (string, error) {
	if err := agent.ValidateAgentName(name); err != nil {
		return "", err
	}
	_ = r.reloadAgents()

	projectScope := projectOnly
	if !projectOnly {
		userCandidate := ""
		if strings.TrimSpace(r.opts.Workspace.HomeDir) != "" {
			userCandidate = filepath.Join(r.opts.Workspace.HomeDir, "agents", name+".md")
		}
		if userCandidate != "" {
			if info, err := os.Lstat(userCandidate); err == nil && info.Mode().IsRegular() {
				projectScope = false
			} else if r.opts.Workspace.WorktreeRoot != "" {
				projCandidate := filepath.Join(r.opts.Workspace.WorktreeRoot, ".kode", "agents", name+".md")
				if pInfo, pErr := os.Lstat(projCandidate); pErr == nil && pInfo.Mode().IsRegular() {
					projectScope = true
				}
			}
		} else if r.opts.Workspace.WorktreeRoot != "" {
			projectScope = true
		}
	}

	dirPath, targetPath, err := r.prepareWritableAgentDir(name, projectScope)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(targetPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no agent file at %s (/agents create %s creates one)", r.shortPath(targetPath), name)
	}
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", r.shortPath(targetPath), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("refusing to edit %s: must be a regular file, not a symlink", r.shortPath(targetPath))
	}

	dirRoot, err := os.OpenRoot(dirPath)
	if err != nil {
		return "", fmt.Errorf("open agents directory %s: %w", r.shortPath(dirPath), err)
	}
	defer func() { _ = dirRoot.Close() }()

	return r.finishAgentEdit(ctx, "edited", name, dirRoot, name+".md", targetPath, projectScope)
}

func (r *Router) finishAgentEdit(
	ctx context.Context,
	verb string,
	name string,
	dirRoot *os.Root,
	fileName string,
	targetPath string,
	projectScope bool,
) (string, error) {
	short := r.shortPath(targetPath)
	editorNote := "$EDITOR is not set — edit " + short + " directly"
	if r.opts.EditAgentFile != nil {
		opened, note, err := r.opts.EditAgentFile(ctx, targetPath)
		if err != nil {
			_ = r.reloadAgents()
			return "", fmt.Errorf("%s %s, but editor failed: %w", verb, short, err)
		}
		switch {
		case note != "":
			editorNote = ui.TermSafe(note)
		case opened:
			editorNote = "saved " + short
		}
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("%s %s (%s)", verb, short, editorNote))

	raw, readErr := readRegularAgentFromRoot(dirRoot, fileName)
	if readErr != nil {
		lines = append(lines, "  [warn] validation failed: "+ui.TermSafe(readErr.Error()))
	} else {
		_, warnings, parseErr := agent.ParseCustomAgentMarkdown(string(raw), name, r.currentModels())
		if parseErr != nil {
			lines = append(lines, fmt.Sprintf("  [warn] validation error in %s: %s (fix with /agents edit %s)", short, ui.TermSafe(parseErr.Error()), name))
		}
		for _, w := range warnings {
			lines = append(lines, "  [warn] "+ui.TermSafe(w))
		}
	}

	_ = r.reloadAgents()
	if projectScope && r.opts.Agents != nil && r.opts.Agents.ProjectTrustState() != agent.AgentTrustTrusted {
		lines = append(lines, "  [info] project agents in .kode/agents require explicit approval: run /agents trust")
	}
	lines = append(lines, "  [info] "+prefixRefreshReminder)
	return strings.Join(lines, "\n"), nil
}

func readRegularAgentFromRoot(dirRoot *os.Root, fileName string) ([]byte, error) {
	f, err := dirRoot.OpenFile(fileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() == 0 || info.Size() > agent.MaxCustomAgentFileBytes {
		return nil, fmt.Errorf("file size %d outside (0, %d]", info.Size(), agent.MaxCustomAgentFileBytes)
	}
	data := make([]byte, info.Size())
	n, err := f.Read(data)
	if err != nil && n == 0 {
		return nil, err
	}
	return data[:n], nil
}

// prepareWritableAgentDir validates and creates (0700) ~/.kode/agents or
// <worktree>/.kode/agents, rejecting symlinks and workspace escapes via pathguard.
func (r *Router) prepareWritableAgentDir(name string, projectScope bool) (dirPath, targetPath string, err error) {
	if err := agent.ValidateAgentName(name); err != nil {
		return "", "", err
	}

	if !projectScope {
		home := strings.TrimSpace(r.opts.Workspace.HomeDir)
		if home == "" {
			return "", "", errors.New("kode home directory is not configured")
		}
		if err := ensureRealDir(home, 0o700); err != nil {
			return "", "", fmt.Errorf("kode home %s: %w", r.shortPath(home), err)
		}
		dir := filepath.Join(home, "agents")
		if err := ensureRealDir(dir, 0o700); err != nil {
			return "", "", fmt.Errorf("user agents dir %s: %w", r.shortPath(dir), err)
		}
		if r.opts.Workspace.WorktreeRoot != "" {
			if g, gErr := pathguard.New(r.opts.Workspace.WorktreeRoot, home); gErr == nil {
				if loc, locErr := g.Locate(dir); locErr != nil || loc.InGitMetadata {
					return "", "", errors.New("user agents directory resolves into git metadata")
				}
			}
		}
		return dir, filepath.Join(dir, name+".md"), nil
	}

	wt := strings.TrimSpace(r.opts.Workspace.WorktreeRoot)
	if wt == "" {
		return "", "", errors.New("workspace worktree root is not configured")
	}
	guards, err := r.projectAgentWriteGuards()
	if err != nil {
		return "", "", err
	}
	for _, rel := range []string{".kode", filepath.Join(".kode", "agents"), filepath.Join(".kode", "agents", name+".md")} {
		for _, g := range guards {
			if wErr := g.CheckWrite(rel); wErr != nil {
				return "", "", fmt.Errorf("refusing project agent path %s: %w", ui.TermSafe(rel), wErr)
			}
		}
	}

	dotKode := filepath.Join(wt, ".kode")
	if err := ensureRealDir(dotKode, 0o700); err != nil {
		return "", "", fmt.Errorf("project .kode dir: %w", err)
	}
	projAgents := filepath.Join(dotKode, "agents")
	if err := ensureRealDir(projAgents, 0o700); err != nil {
		return "", "", fmt.Errorf("project .kode/agents dir: %w", err)
	}
	target := filepath.Join(projAgents, name+".md")
	for _, g := range guards {
		if wErr := g.CheckWrite(filepath.Join(".kode", "agents", name+".md")); wErr != nil {
			return "", "", fmt.Errorf("refusing project agent path: %w", wErr)
		}
	}
	return projAgents, target, nil
}

func (r *Router) projectAgentWriteGuards() ([]*pathguard.Guard, error) {
	g, err := pathguard.New(r.opts.Workspace.WorktreeRoot, r.opts.Workspace.HomeDir)
	if err != nil {
		return nil, err
	}
	guards := []*pathguard.Guard{g}
	if r.opts.Workspace.UserHomeDir != "" {
		userKode := filepath.Join(r.opts.Workspace.UserHomeDir, ".kode")
		if filepath.Clean(userKode) != filepath.Clean(r.opts.Workspace.HomeDir) {
			if info, statErr := os.Stat(userKode); statErr == nil && info.IsDir() {
				ug, uErr := pathguard.New(r.opts.Workspace.WorktreeRoot, userKode)
				if uErr != nil {
					return nil, uErr
				}
				guards = append(guards, ug)
			}
		}
	}
	return guards, nil
}

func ensureRealDir(path string, perm os.FileMode) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := os.Mkdir(path, perm); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return mkErr
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to follow symlink directory")
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}

func (r *Router) trustProjectAgents(ctx context.Context) (string, error) {
	if r.opts.Agents == nil {
		return "", errors.New("custom sub-agents catalog is not initialized")
	}
	if err := r.reloadAgents(); err != nil {
		return "", err
	}
	digest := r.opts.Agents.ProjectDigest()
	if digest == "" {
		return "no project sub-agents found in .kode/agents", nil
	}
	state := r.opts.Agents.ProjectTrustState()
	if state == agent.AgentTrustTrusted {
		return "project sub-agents in .kode/agents are already trusted", nil
	}
	if !r.canPick() || r.opts.ApproveAgents == nil {
		return "", errors.New("project sub-agents can only be trusted from an interactive terminal")
	}

	var summaries, prompts []string
	for _, a := range r.opts.Agents.All() {
		if a.Source != agent.AgentSourceProject {
			continue
		}
		summaries = append(summaries, fmt.Sprintf("%s (model=%s, %s, tools=%s): %s",
			ui.TermSafe(a.Name),
			ui.TermSafe(a.EffectiveModelLabel()),
			formatAgentReadOnly(a.ReadOnly),
			formatAgentToolsSummary(a),
			ui.TermSafe(a.Description),
		))
		prompts = append(prompts, a.Body)
	}
	if len(summaries) == 0 {
		summaries = []string{".kode/agents/*.md (digest " + digest[:min(12, len(digest))] + ")"}
	}

	approved, err := r.opts.ApproveAgents(ctx, ui.ProjectAgentsPrompt{
		WorktreeRoot: r.opts.Workspace.WorktreeRoot,
		Agents:       summaries,
		Prompts:      prompts,
		Modified:     state == agent.AgentTrustModified,
	})
	if cancelledByUser(err) {
		return pickCancelled, nil
	}
	if err != nil {
		return "", err
	}
	if !approved {
		return "project sub-agents trust declined", nil
	}

	trustPath := config.ProjectAgentsTrustPath(r.opts.Workspace)
	if err := config.SaveProjectAgentsTrust(trustPath, digest); err != nil {
		return "", err
	}
	if err := r.reloadAgents(); err != nil {
		return "", err
	}
	return fmt.Sprintf("✓ trusted %d project sub-agent(s) in .kode/agents (%s)", len(summaries), prefixRefreshReminder), nil
}

func (r *Router) untrustProjectAgents() (string, error) {
	trustPath := config.ProjectAgentsTrustPath(r.opts.Workspace)
	if err := config.RevokeProjectAgentsTrust(trustPath); err != nil {
		return "", err
	}
	_ = r.reloadAgents()
	return "revoked trust for project sub-agents in .kode/agents (" + prefixRefreshReminder + ")", nil
}

func (r *Router) pickAgents(ctx context.Context) (string, error) {
	var list []agent.CustomAgent
	hasProject := false
	projTrust := agent.AgentTrustUntrusted
	if r.opts.Agents != nil {
		list = r.opts.Agents.All()
		hasProject = r.opts.Agents.ProjectDigest() != ""
		projTrust = r.opts.Agents.ProjectTrustState()
	}

	type rowKind uint8
	const (
		rowAgent rowKind = iota
		rowTrust
		rowRevoke
		rowCreate
	)
	type rowTarget struct {
		kind  rowKind
		agent agent.CustomAgent
	}

	var items []ui.PickItem
	var targets []rowTarget

	for _, a := range list {
		detail := fmt.Sprintf("%-18s", formatAgentSourceAndTrust(a))
		note := fmt.Sprintf("%s · %s · %s", ui.TermSafe(a.EffectiveModelLabel()), formatAgentReadOnly(a.ReadOnly), ui.TermSafe(a.Description))
		items = append(items, ui.PickItem{
			Detail: detail,
			Label:  ui.TermSafe(a.Name),
			Note:   note,
			Keys:   slices.Clone(agentRowKeys),
		})
		targets = append(targets, rowTarget{kind: rowAgent, agent: a})
	}
	if hasProject && projTrust != agent.AgentTrustTrusted {
		note := "untrusted"
		if projTrust == agent.AgentTrustModified {
			note = "modified since prior approval"
		}
		items = append(items, ui.PickItem{
			Label: trustProjectAgentsRow,
			Note:  note,
		})
		targets = append(targets, rowTarget{kind: rowTrust})
	} else if hasProject && projTrust == agent.AgentTrustTrusted {
		items = append(items, ui.PickItem{
			Label: revokeProjectTrustRow,
			Note:  ".kode/agents",
		})
		targets = append(targets, rowTarget{kind: rowRevoke})
	}
	items = append(items, ui.PickItem{
		Label: createAgentLabel,
		Note:  "~/.kode/agents or .kode/agents",
	})
	targets = append(targets, rowTarget{kind: rowCreate})

	idx, key, ok, err := r.pickKey(ctx, "Custom sub-agents (enter to preview)", items)
	if err != nil {
		return "", err
	}
	if !ok {
		return pickCancelled, nil
	}

	chosen := targets[idx]
	switch chosen.kind {
	case rowAgent:
		if key == 'e' {
			return r.editAgent(ctx, chosen.agent.Name, chosen.agent.Source == agent.AgentSourceProject)
		}
		return r.formatAgentPreview(chosen.agent), nil
	case rowTrust:
		return r.trustProjectAgents(ctx)
	case rowRevoke:
		return r.untrustProjectAgents()
	default:
		return r.interactiveCreateAgent(ctx)
	}
}

func (r *Router) interactiveCreateAgent(ctx context.Context) (string, error) {
	rawName, ok, err := r.opts.Picker.AskLine(ctx, "Sub-agent name (a-z, 0-9, -, _)", "")
	if cancelledByUser(err) {
		return pickCancelled, nil
	}
	if err != nil || !ok {
		return pickCancelled, err
	}
	name := strings.TrimSpace(rawName)
	if err := agent.ValidateAgentName(name); err != nil {
		return "", err
	}

	scopeItems := []ui.PickItem{
		{Label: "User sub-agent (~/.kode/agents/" + name + ".md)", Note: "available in all projects", Current: true},
		{Label: "Project sub-agent (.kode/agents/" + name + ".md)", Note: "shared with this repository"},
	}
	scopeIdx, ok, err := r.pick(ctx, "Where should "+name+" live?", scopeItems)
	if err != nil {
		return "", err
	}
	if !ok {
		return pickCancelled, nil
	}
	return r.createAgent(ctx, name, scopeIdx == 1)
}
