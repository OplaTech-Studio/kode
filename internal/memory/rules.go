// Package memory manages hierarchical AGENTS.md/CLAUDE.md rules, cwd-scoped
// session persistence (/resume), pinned MEMORY.md (<= 150 lines), the Temporal
// Memory Engine contract, and memory_search / memory_upsert tools.
package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

var subdirFenceCloseRe = regexp.MustCompile(`(?i)<\s*/\s*subdir_rules\s*>`)

// SubdirTrackerOptions configures cache-safe lazy loading of subdirectory rule files.
type SubdirTrackerOptions struct {
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	// Authorizer holds the read rules of a caller that ctx names no agent for.
	Authorizer *agent.Authorizer
	// OnLoaded, when set, is told each rule file that the agent of ctx gets.
	OnLoaded func(ctx context.Context, slashRel string)
}

// SubdirTracker attaches <subdir>/AGENTS.md (or CLAUDE.md) to read_file and
// read_outline tool results, keeping the Frozen Session Prefix Snapshot
// immutable. Which directories an agent has already received is kept by that
// agent's Session (agent.DeliveredRules, carried in ctx), so each agent gets a
// directory's rules once per stretch of history that still holds them.
type SubdirTracker struct {
	rules      *agent.WorkspaceRules
	authorizer *agent.Authorizer
	onLoaded   func(ctx context.Context, slashRel string)
}

// NewSubdirTracker creates a SubdirTracker confined to opts.WorkspaceRoot.
func NewSubdirTracker(opts SubdirTrackerOptions) (*SubdirTracker, error) {
	if opts.WorkspaceRoot == nil {
		return nil, errors.New("memory: WorkspaceRoot (*os.Root) is required")
	}
	ws := opts.Workspace
	rules, err := agent.NewWorkspaceRules(opts.WorkspaceRoot, ws.WorktreeRoot, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	return &SubdirTracker{rules: rules, authorizer: opts.Authorizer, onLoaded: opts.OnLoaded}, nil
}

// LoadOnce inspects the ancestor directories of relDir, from outermost to
// innermost, that the agent running in ctx has not received yet, and returns
// any AGENTS.md (or CLAUDE.md) rules they hold.
func (t *SubdirTracker) LoadOnce(ctx context.Context, relDir string) string {
	if t == nil || t.rules == nil {
		return ""
	}
	toLoad := agent.DeliveredRulesFromContext(ctx).Claim(unseenCandidateAncestors(relDir))
	auth := tools.AgentFromContext(ctx, t.authorizer, nil).Authorizer
	var sections []string
	for _, slashDir := range toLoad {
		if text, sourceRel := t.rules.Read(slashDir, agent.MaxSubdirRulesBytes, auth); text != "" {
			safe := subdirFenceCloseRe.ReplaceAllString(text, "&lt;/subdir_rules&gt;")
			sections = append(sections, "["+sourceRel+"]\n"+safe)
			if t.onLoaded != nil {
				t.onLoaded(ctx, sourceRel)
			}
		}
	}
	return strings.Join(sections, "\n\n")
}

func unseenCandidateAncestors(rawRelDir string) []string {
	cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rawRelDir)))
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil
	}
	lower := strings.ToLower(cleaned)
	if lower == tools.WorktreesDir || strings.HasPrefix(lower, tools.WorktreesDir+"/") {
		return nil
	}

	parts := strings.Split(cleaned, "/")
	out := make([]string, 0, len(parts))
	var cur strings.Builder
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if strings.EqualFold(p, ".git") {
			return nil
		}
		if cur.Len() > 0 {
			cur.WriteByte('/')
		}
		cur.WriteString(p)
		out = append(out, cur.String())
	}
	return out
}
