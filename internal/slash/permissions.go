package slash

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// PermissionController reads and changes the session's permission mode and
// command rules. Modes are named the way the footer shows them ("accept
// edits").
type PermissionController interface {
	Mode() string
	CycleMode() string
	// Modes lists every mode in shift+tab order; SetMode switches to one.
	Modes() []string
	SetMode(name string) error
	// Rules lists every rule with its source; RuleFile is the file a source
	// is saved in ("" when it is not saved).
	Rules() []config.PermissionRule
	RuleFile(src config.RuleSource) string
	// EditRule adds (from empty), removes (to empty) or moves a rule, saves
	// it and applies it to the session at once.
	EditRule(src config.RuleSource, from, to config.RuleList, prefix string) error
}

// WebDomainController reads and changes allowed or denied web domains in
// /permissions (optional extension of PermissionController).
type WebDomainController interface {
	Domains() []config.DomainRule
	EditDomain(src config.RuleSource, from, to config.RuleList, domain string) error
}

// MCPToolPermissionController reads and changes allowed or denied MCP tools in
// /permissions (optional extension of PermissionController).
type MCPToolPermissionController interface {
	MCPTools() []config.MCPToolRule
	EditMCPTool(src config.RuleSource, from, to config.RuleList, tool string) error
}

// RemoteTrust is this checkout's kode server trust (remote.yaml).
type RemoteTrust struct {
	Key, Server   string
	Trusted, Code bool
}

// RemoteTrustController reads and revokes the remote memory trust of this
// checkout.
type RemoteTrustController interface {
	RemoteTrust() (RemoteTrust, error)
	RevokeRemoteTrust() error
}

// permissionAlias is the second name of /permissions.
const permissionAlias = "permission"

var (
	ruleKeys   = []ui.PickKey{{Key: 'd', Label: "remove"}, {Key: 'm', Label: "move"}}
	revokeKeys = []ui.PickKey{{Key: 'd', Label: "revoke"}}
)

const addRuleLabel = "+ Add a rule…"

// moveToLabel starts the pick item that moves a rule, a domain or a tool to
// the other list, which it names.
const moveToLabel = "Move to "

// handlePermissions is /permissions: a picker with the mode, every rule and
// the remote memory trust when someone can answer, the same as text
// otherwise; /permissions cycle switches to the next mode.
func (r *Router) handlePermissions(ctx context.Context, args string) (string, error) {
	if r.opts.Permissions == nil {
		return "permission controller is not initialized", nil
	}
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "cycle":
		return "permission mode set to " + r.opts.Permissions.CycleMode(), nil
	case "":
	default:
		return "", errors.New("usage: /permissions or /permissions cycle")
	}
	if r.canPick() {
		return r.pickPermissions(ctx)
	}
	return r.permissionsText(), nil
}

// ruleSourceNote says where a rule is kept.
func ruleSourceNote(src config.RuleSource) string {
	switch src {
	case config.SourceGlobal:
		return "all projects · ~/.kode/config.yaml"
	case config.SourceProject:
		return "this project · permissions.yaml"
	case config.SourceRepo:
		return "repository .kode.yaml · read-only"
	default:
		return "this session only"
	}
}

func ruleLabel(rule config.PermissionRule) string {
	return fmt.Sprintf("%-5s  %s", rule.List, ui.TermSafe(rule.Prefix))
}

func domainLabel(rule config.DomainRule) string {
	return fmt.Sprintf("%-5s  %s", rule.List, ui.TermSafe(rule.Domain))
}

func pickerDomainLabel(rule config.DomainRule) string {
	return fmt.Sprintf("web %-5s  %s", rule.List, ui.TermSafe(rule.Domain))
}

func mcpToolLabel(rule config.MCPToolRule) string {
	return fmt.Sprintf("%-5s  %s", rule.List, ui.TermSafe(rule.Tool))
}

func pickerMCPToolLabel(rule config.MCPToolRule) string {
	return fmt.Sprintf("mcp %-5s  %s", rule.List, ui.TermSafe(rule.Tool))
}

func (r *Router) webDomains() ([]config.DomainRule, WebDomainController) {
	dc, ok := r.opts.Permissions.(WebDomainController)
	if !ok || dc == nil {
		return nil, nil
	}
	return dc.Domains(), dc
}

func (r *Router) mcpTools() ([]config.MCPToolRule, MCPToolPermissionController) {
	mc, ok := r.opts.Permissions.(MCPToolPermissionController)
	if !ok || mc == nil {
		return nil, nil
	}
	return mc.MCPTools(), mc
}

// remoteTrust is the checkout's remote trust; ok is false when none is recorded.
func (r *Router) remoteTrust() (RemoteTrust, bool, error) {
	if r.opts.RemoteTrust == nil {
		return RemoteTrust{}, false, nil
	}
	t, err := r.opts.RemoteTrust.RemoteTrust()
	return t, err == nil && t.Key != "", err
}

func remoteTrustNote(t RemoteTrust) string {
	state := "revoked"
	if t.Trusted {
		state = "trusted"
	}
	host := t.Server
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	note := joinNote(state, ui.TermSafe(host))
	if t.Trusted && t.Code {
		note = joinNote(note, "code upload on")
	}
	return note
}

// permissionsText is /permissions without a terminal: the mode, the sandbox,
// every rule with its source and the remote memory trust.
func (r *Router) permissionsText() string {
	sbLine := "not checked"
	if st := r.opts.SandboxStatus; st != nil {
		if st.Available {
			sbLine = fmt.Sprintf("%s (%s)", st.Backend, st.Detail)
		} else {
			sbLine = fmt.Sprintf("unavailable (%s)", st.Detail)
		}
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "permissions:\n  mode     %s (shift+tab or /permissions cycle to switch)\n  sandbox  %s",
		r.opts.Permissions.Mode(), sbLine)
	rules := r.opts.Permissions.Rules()
	if len(rules) == 0 {
		b.WriteString("\nrules: none")
	} else {
		b.WriteString("\nrules:")
		width := 0
		for _, rule := range rules {
			width = max(width, len([]rune(ruleLabel(rule))))
		}
		for _, rule := range rules {
			_, _ = fmt.Fprintf(&b, "\n  %-*s  %s", width, ruleLabel(rule), ruleSourceNote(rule.Source))
		}
	}
	if domains, dc := r.webDomains(); dc != nil {
		if len(domains) == 0 {
			b.WriteString("\nweb domains: none")
		} else {
			b.WriteString("\nweb domains:")
			width := 0
			for _, d := range domains {
				width = max(width, len([]rune(domainLabel(d))))
			}
			for _, d := range domains {
				_, _ = fmt.Fprintf(&b, "\n  %-*s  %s", width, domainLabel(d), ruleSourceNote(d.Source))
			}
		}
	}
	if mcpRules, mc := r.mcpTools(); mc != nil {
		if len(mcpRules) == 0 {
			b.WriteString("\nmcp tools: none")
		} else {
			b.WriteString("\nmcp tools:")
			width := 0
			for _, t := range mcpRules {
				width = max(width, len([]rune(mcpToolLabel(t))))
			}
			for _, t := range mcpRules {
				_, _ = fmt.Fprintf(&b, "\n  %-*s  %s", width, mcpToolLabel(t), ruleSourceNote(t.Source))
			}
		}
	}
	if t, ok, err := r.remoteTrust(); err != nil {
		b.WriteString("\nremote memory: unreadable (" + ui.TermSafe(err.Error()) + ")")
	} else if ok {
		b.WriteString("\nremote memory:\n  " + ui.TermSafe(t.Key) + "  " + remoteTrustNote(t))
	}
	return b.String()
}

// pickPermissions lists the mode, the rules, the remote trust and "+ Add a
// rule…". Enter on the mode switches it; d removes a rule (asking first) and
// m moves it to another list; d on the remote row revokes the trust.
func (r *Router) pickPermissions(ctx context.Context) (string, error) {
	perms := r.opts.Permissions
	rules := perms.Rules()
	domains, domainCtl := r.webDomains()
	mcpRules, mcpCtl := r.mcpTools()
	items := []ui.PickItem{{Label: "Mode", Note: perms.Mode() + " · enter to switch, or shift+tab"}}
	for _, rule := range rules {
		item := ui.PickItem{Label: ruleLabel(rule), Note: ruleSourceNote(rule.Source)}
		if rule.Source != config.SourceRepo {
			item.Keys = ruleKeys
		}
		items = append(items, item)
	}
	for _, d := range domains {
		items = append(items, ui.PickItem{
			Label: pickerDomainLabel(d),
			Note:  ruleSourceNote(d.Source),
			Keys:  ruleKeys,
		})
	}
	for _, m := range mcpRules {
		item := ui.PickItem{
			Label: pickerMCPToolLabel(m),
			Note:  ruleSourceNote(m.Source),
		}
		if m.Source != config.SourceRepo {
			item.Keys = ruleKeys
		}
		items = append(items, item)
	}
	trust, hasTrust, err := r.remoteTrust()
	if err != nil {
		return "", err
	}
	if hasTrust {
		item := ui.PickItem{Label: "Remote memory  " + ui.TermSafe(trust.Key), Note: remoteTrustNote(trust)}
		if trust.Trusted {
			item.Keys = revokeKeys
		}
		items = append(items, item)
	}
	items = append(items, ui.PickItem{Label: addRuleLabel})

	idx, key, ok, err := r.pickKey(ctx, "Permissions", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch {
	case idx == 0:
		return r.pickMode(ctx)
	case idx == len(items)-1:
		return r.addRule(ctx)
	case hasTrust && idx == len(items)-2:
		return r.revokeRemoteTrust(ctx, trust)
	case idx > len(rules) && idx <= len(rules)+len(domains):
		return r.editPickedDomain(ctx, domainCtl, domains[idx-1-len(rules)], key)
	case idx > len(rules)+len(domains) && idx <= len(rules)+len(domains)+len(mcpRules):
		return r.editPickedMCPTool(ctx, mcpCtl, mcpRules[idx-1-len(rules)-len(domains)], key)
	}
	rule := rules[idx-1]
	if rule.Source == config.SourceRepo {
		return ui.TermSafe(rule.Prefix) + " comes from the repository's .kode.yaml; edit that file to change it", nil
	}
	if key == 0 {
		actions := []ui.PickItem{{Label: "Remove"}}
		for _, l := range otherLists(rule.List) {
			actions = append(actions, ui.PickItem{Label: moveToLabel + string(l)})
		}
		ai, ok, err := r.pick(ctx, "Rule "+ruleLabel(rule), actions)
		if err != nil || !ok {
			return pickCancelled, err
		}
		if ai > 0 {
			return r.moveRule(rule, otherLists(rule.List)[ai-1])
		}
		key = 'd'
	}
	if key == 'm' {
		others := otherLists(rule.List)
		ti, ok, err := r.pick(ctx, "Move "+ui.TermSafe(rule.Prefix)+" to", listItems(others))
		if err != nil || !ok {
			return pickCancelled, err
		}
		return r.moveRule(rule, others[ti])
	}
	yes, err := r.confirm(ctx, fmt.Sprintf("Remove the %s rule %q (%s)?", rule.List, ui.TermSafe(rule.Prefix), ruleSourceNote(rule.Source)))
	if err != nil || !yes {
		return pickCancelled, err
	}
	if err := r.opts.Permissions.EditRule(rule.Source, rule.List, "", rule.Prefix); err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %s rule %s (%s)", rule.List, ui.TermSafe(rule.Prefix), ruleSourceNote(rule.Source)), nil
}

func otherLists(l config.RuleList) []config.RuleList {
	return slices.DeleteFunc(slices.Clone(config.RuleLists), func(o config.RuleList) bool { return o == l })
}

// listItems names what each list does.
func listItems(lists []config.RuleList) []ui.PickItem {
	notes := map[config.RuleList]string{
		config.RuleAllow: "run without asking",
		config.RuleAsk:   "always ask first, in every mode",
		config.RuleDeny:  "never run",
	}
	items := make([]ui.PickItem, len(lists))
	for i, l := range lists {
		items[i] = ui.PickItem{Label: string(l), Note: notes[l]}
	}
	return items
}

func (r *Router) moveRule(rule config.PermissionRule, to config.RuleList) (string, error) {
	if err := r.opts.Permissions.EditRule(rule.Source, rule.List, to, rule.Prefix); err != nil {
		return "", err
	}
	return fmt.Sprintf("moved %s from %s to %s (%s)", ui.TermSafe(rule.Prefix), rule.List, to, ruleSourceNote(rule.Source)), nil
}

func (r *Router) pickMode(ctx context.Context) (string, error) {
	perms := r.opts.Permissions
	modes := perms.Modes()
	cur := perms.Mode()
	items := make([]ui.PickItem, len(modes))
	for i, m := range modes {
		items[i] = ui.PickItem{Label: m, Current: m == cur}
	}
	idx, ok, err := r.pick(ctx, "Permission mode", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if err := perms.SetMode(modes[idx]); err != nil {
		return "", err
	}
	return "permission mode set to " + modes[idx], nil
}

// addRule asks for a command prefix, the list and where to keep it.
func (r *Router) addRule(ctx context.Context) (string, error) {
	prefix, ok, err := r.askLine(ctx, "Command prefix (for example: go test)", "")
	if err != nil || !ok || prefix == "" {
		return pickCancelled, err
	}
	li, ok, err := r.pick(ctx, "Add "+ui.TermSafe(prefix)+" to", listItems(config.RuleLists))
	if err != nil || !ok {
		return pickCancelled, err
	}
	list := config.RuleLists[li]
	scopes := []config.RuleSource{config.SourceProject}
	if r.opts.Permissions.RuleFile(config.SourceGlobal) != "" {
		scopes = append(scopes, config.SourceGlobal)
	}
	scopes = append(scopes, config.SourceSession)
	items := make([]ui.PickItem, len(scopes))
	for i, s := range scopes {
		items[i] = ui.PickItem{Label: ruleSourceNote(s)}
	}
	si, ok, err := r.pick(ctx, "Keep the rule for", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if err := r.opts.Permissions.EditRule(scopes[si], "", list, prefix); err != nil {
		return "", err
	}
	return fmt.Sprintf("added %s rule %s (%s)", list, ui.TermSafe(prefix), ruleSourceNote(scopes[si])), nil
}

func (r *Router) revokeRemoteTrust(ctx context.Context, t RemoteTrust) (string, error) {
	if !t.Trusted {
		return "remote memory for " + ui.TermSafe(t.Key) + " is not trusted in this checkout", nil
	}
	yes, err := r.confirm(ctx, "Stop syncing memory with "+ui.TermSafe(t.Key)+" from this checkout?")
	if err != nil || !yes {
		return pickCancelled, err
	}
	if err := r.opts.RemoteTrust.RevokeRemoteTrust(); err != nil {
		return "", err
	}
	return "revoked remote memory trust for " + ui.TermSafe(t.Key) + "; the next memory call asks again (auto mode trusts it again)", nil
}

func (r *Router) editPickedDomain(ctx context.Context, dc WebDomainController, d config.DomainRule, key rune) (string, error) {
	if dc == nil {
		return "", errors.New("web domain permissions are not initialized")
	}
	otherList := config.RuleDeny
	if d.List == config.RuleDeny {
		otherList = config.RuleAllow
	}
	if key == 0 {
		actions := []ui.PickItem{
			{Label: "Remove"},
			{Label: moveToLabel + string(otherList)},
		}
		ai, ok, err := r.pick(ctx, "Web domain "+domainLabel(d), actions)
		if err != nil || !ok {
			return pickCancelled, err
		}
		if ai == 1 {
			key = 'm'
		} else {
			key = 'd'
		}
	}
	if key == 'm' {
		if err := dc.EditDomain(d.Source, d.List, otherList, d.Domain); err != nil {
			return "", err
		}
		return fmt.Sprintf("moved web domain %s from %s to %s (%s)", ui.TermSafe(d.Domain), d.List, otherList, ruleSourceNote(d.Source)), nil
	}
	yes, err := r.confirm(ctx, fmt.Sprintf("Remove the %s web domain %q (%s)?", d.List, ui.TermSafe(d.Domain), ruleSourceNote(d.Source)))
	if err != nil || !yes {
		return pickCancelled, err
	}
	if err := dc.EditDomain(d.Source, d.List, "", d.Domain); err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %s web domain %s (%s)", d.List, ui.TermSafe(d.Domain), ruleSourceNote(d.Source)), nil
}

func (r *Router) editPickedMCPTool(ctx context.Context, mc MCPToolPermissionController, t config.MCPToolRule, key rune) (string, error) {
	if mc == nil {
		return "", errors.New("MCP tool permissions are not initialized")
	}
	if t.Source == config.SourceRepo {
		return ui.TermSafe(t.Tool) + " comes from the repository's .kode.yaml; edit that file to change it", nil
	}
	otherList := config.RuleDeny
	if t.List == config.RuleDeny {
		otherList = config.RuleAllow
	}
	if key == 0 {
		actions := []ui.PickItem{
			{Label: "Remove"},
			{Label: moveToLabel + string(otherList)},
		}
		ai, ok, err := r.pick(ctx, "MCP tool "+mcpToolLabel(t), actions)
		if err != nil || !ok {
			return pickCancelled, err
		}
		if ai == 1 {
			key = 'm'
		} else {
			key = 'd'
		}
	}
	if key == 'm' {
		if err := mc.EditMCPTool(t.Source, t.List, otherList, t.Tool); err != nil {
			return "", err
		}
		return fmt.Sprintf("moved MCP tool %s from %s to %s (%s)", ui.TermSafe(t.Tool), t.List, otherList, ruleSourceNote(t.Source)), nil
	}
	yes, err := r.confirm(ctx, fmt.Sprintf("Remove the %s MCP tool %q (%s)?", t.List, ui.TermSafe(t.Tool), ruleSourceNote(t.Source)))
	if err != nil || !yes {
		return pickCancelled, err
	}
	if err := mc.EditMCPTool(t.Source, t.List, "", t.Tool); err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %s MCP tool %s (%s)", t.List, ui.TermSafe(t.Tool), ruleSourceNote(t.Source)), nil
}
