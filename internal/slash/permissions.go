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
	// ModeDoes says what a mode does.
	ModeDoes(name string) string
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

// OutsideController says whether the user has turned the sandbox off, lists the kinds of
// commands that may run outside it in this session, and takes one back (optional extension
// of PermissionController).
type OutsideController interface {
	SandboxOff() bool
	OutsideKinds() []string
	TakeBackOutside(kind string)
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

func ruleNote(rule config.PermissionRule) string { return ruleSourceNote(rule.Source) }

func domainNote(rule config.DomainRule) string { return ruleSourceNote(rule.Source) }

func mcpToolNote(rule config.MCPToolRule) string { return ruleSourceNote(rule.Source) }

// repoRuleNote is the answer to editing a rule the repository's .kode.yaml
// owns: name is the value of the rule that was asked for.
func repoRuleNote(name string) string {
	return name + " comes from the repository's .kode.yaml; edit that file to change it"
}

// editKeys are the remove and move keys of a rule row: a rule the
// repository's .kode.yaml owns is read-only here.
func editKeys(src config.RuleSource) []ui.PickKey {
	if src == config.SourceRepo {
		return nil
	}
	return ruleKeys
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

func (r *Router) sandboxOff() bool {
	oc, ok := r.opts.Permissions.(OutsideController)
	return ok && oc.SandboxOff()
}

func (r *Router) whySandboxOff() string {
	if r.opts.Config.Permissions.SandboxOff() {
		return "off, as permissions.sandbox in your config says"
	}
	return "off in this session"
}

func (r *Router) outsideKinds() ([]string, OutsideController) {
	oc, ok := r.opts.Permissions.(OutsideController)
	if !ok || oc == nil {
		return nil, nil
	}
	return oc.OutsideKinds(), oc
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

// ruleColumn is one titled list of rules in the text of /permissions: the
// heading, the rules and how each one is labelled and where it is kept.
type ruleColumn[T any] struct {
	heading string
	rules   []T
	label   func(T) string
	note    func(T) string
}

// writeTo writes the column into b: "none" under the heading when it holds no
// rule, else every rule labelled in one padded column with its note.
func (c ruleColumn[T]) writeTo(b *strings.Builder) {
	b.WriteByte('\n')
	b.WriteString(c.heading)
	if len(c.rules) == 0 {
		b.WriteString(": none")
		return
	}
	b.WriteString(":")
	width := 0
	for _, rule := range c.rules {
		width = max(width, len([]rune(c.label(rule))))
	}
	for _, rule := range c.rules {
		_, _ = fmt.Fprintf(b, "\n  %-*s  %s", width, c.label(rule), c.note(rule))
	}
}

// sandboxLine says whether commands run in the sandbox and in which backend.
func (r *Router) sandboxLine() string {
	st := r.opts.SandboxStatus
	switch {
	case r.sandboxOff():
		return r.whySandboxOff() + ": commands run with all your rights; auto mode runs builds and tests at once"
	case st == nil:
		return "not checked"
	case st.Available:
		return fmt.Sprintf("%s (%s)", st.Backend, st.Detail)
	}
	return fmt.Sprintf("unavailable (%s)", st.Detail)
}

// permissionsText is /permissions without a terminal: the mode, the sandbox,
// every rule with its source and the remote memory trust.
func (r *Router) permissionsText() string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "permissions:\n  mode     %s (shift+tab or /permissions cycle to switch)\n  sandbox  %s",
		r.opts.Permissions.Mode(), r.sandboxLine())
	ruleColumn[config.PermissionRule]{
		heading: "rules", rules: r.opts.Permissions.Rules(), label: ruleLabel, note: ruleNote,
	}.writeTo(&b)
	if domains, ctl := r.webDomains(); ctl != nil {
		ruleColumn[config.DomainRule]{
			heading: "web domains", rules: domains, label: domainLabel, note: domainNote,
		}.writeTo(&b)
	}
	if tools, ctl := r.mcpTools(); ctl != nil {
		ruleColumn[config.MCPToolRule]{
			heading: "mcp tools", rules: tools, label: mcpToolLabel, note: mcpToolNote,
		}.writeTo(&b)
	}
	if kinds, _ := r.outsideKinds(); len(kinds) > 0 {
		ruleColumn[string]{
			heading: "outside the sandbox", rules: kinds, label: ui.TermSafe, note: func(string) string { return ruleSourceNote(config.SourceSession) },
		}.writeTo(&b)
	}
	r.writeRemoteTrust(&b)
	return b.String()
}

// writeRemoteTrust writes the remote memory section: why the trust cannot be
// read, nothing at all when none is recorded, else the key with its note.
func (r *Router) writeRemoteTrust(b *strings.Builder) {
	t, ok, err := r.remoteTrust()
	switch {
	case err != nil:
		b.WriteString("\nremote memory: unreadable (" + ui.TermSafe(err.Error()) + ")")
	case ok:
		b.WriteString("\nremote memory:\n  " + ui.TermSafe(t.Key) + "  " + remoteTrustNote(t))
	}
}

// permissionAction is one row of the /permissions picker: the item it shows
// and what choosing it does, with the key that chose it.
type permissionAction struct {
	ui.PickItem
	run func(ctx context.Context, key rune) (string, error)
}

// pickPermissions lists the mode, the rules, the remote trust and "+ Add a
// rule…". Enter on the mode switches it; d removes a rule (asking first) and
// m moves it to another list; d on the remote row revokes the trust.
func (r *Router) pickPermissions(ctx context.Context) (string, error) {
	rows, err := r.permissionRows()
	if err != nil {
		return "", err
	}
	items := make([]ui.PickItem, len(rows))
	for i, row := range rows {
		items[i] = row.PickItem
	}
	idx, key, ok, err := r.pickKey(ctx, "Permissions", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	return rows[idx].run(ctx, key)
}

// permissionRows is what the picker lists, in order: the mode row, every rule
// of each kind, the remote trust row when one is recorded, and "+ Add a
// rule…" last. An unreadable trust is the error.
func (r *Router) permissionRows() ([]permissionAction, error) {
	perms := r.opts.Permissions
	rows := []permissionAction{{
		PickItem: ui.PickItem{Label: "Mode", Note: perms.Mode() + " · enter to switch; shift+tab does it in the input box"},
		run:      func(ctx context.Context, _ rune) (string, error) { return r.pickMode(ctx) },
	}}
	for _, rule := range perms.Rules() {
		rows = append(rows, permissionAction{
			PickItem: ui.PickItem{Label: ruleLabel(rule), Note: ruleSourceNote(rule.Source), Keys: editKeys(rule.Source)},
			run:      func(ctx context.Context, key rune) (string, error) { return r.actOnRule(ctx, rule, key) },
		})
	}
	domains, domainCtl := r.webDomains()
	for _, d := range domains {
		rows = append(rows, permissionAction{
			PickItem: ui.PickItem{Label: pickerDomainLabel(d), Note: ruleSourceNote(d.Source), Keys: ruleKeys},
			run:      func(ctx context.Context, key rune) (string, error) { return r.editPickedDomain(ctx, domainCtl, d, key) },
		})
	}
	mcpRules, mcpCtl := r.mcpTools()
	for _, m := range mcpRules {
		rows = append(rows, permissionAction{
			PickItem: ui.PickItem{Label: pickerMCPToolLabel(m), Note: ruleSourceNote(m.Source), Keys: editKeys(m.Source)},
			run:      func(ctx context.Context, key rune) (string, error) { return r.editPickedMCPTool(ctx, mcpCtl, m, key) },
		})
	}
	kinds, outsideCtl := r.outsideKinds()
	for _, kind := range kinds {
		rows = append(rows, permissionAction{
			PickItem: ui.PickItem{Label: "outside the sandbox  " + ui.TermSafe(kind), Note: ruleSourceNote(config.SourceSession), Keys: revokeKeys},
			run: func(context.Context, rune) (string, error) {
				outsideCtl.TakeBackOutside(kind)
				return "kode asks again before " + ui.TermSafe(kind) + " runs outside the sandbox", nil
			},
		})
	}
	trust, hasTrust, err := r.remoteTrust()
	if err != nil {
		return nil, err
	}
	if hasTrust {
		rows = append(rows, permissionAction{
			PickItem: ui.PickItem{Label: "Remote memory  " + ui.TermSafe(trust.Key), Note: remoteTrustNote(trust), Keys: remoteTrustKeys(trust)},
			run:      func(ctx context.Context, _ rune) (string, error) { return r.revokeRemoteTrust(ctx, trust) },
		})
	}
	rows = append(rows, permissionAction{
		PickItem: ui.PickItem{Label: addRuleLabel},
		run:      func(ctx context.Context, _ rune) (string, error) { return r.addRule(ctx) },
	})
	return rows, nil
}

// remoteTrustKeys lets a trusted remote memory be revoked, and nothing else.
func remoteTrustKeys(t RemoteTrust) []ui.PickKey {
	if !t.Trusted {
		return nil
	}
	return revokeKeys
}

// actOnRule is what choosing a command rule row does: a rule the repository's
// .kode.yaml owns only says where to edit it, Enter asks whether to remove the
// rule or move it, m moves it and d removes it after asking.
func (r *Router) actOnRule(ctx context.Context, rule config.PermissionRule, key rune) (string, error) {
	if rule.Source == config.SourceRepo {
		return repoRuleNote(ui.TermSafe(rule.Prefix)), nil
	}
	switch key {
	case 0:
		return r.pickRuleAction(ctx, rule)
	case 'm':
		return r.pickRuleMove(ctx, rule)
	}
	return r.removeRule(ctx, rule)
}

// pickRuleAction asks whether the rule is removed or moved to another list.
func (r *Router) pickRuleAction(ctx context.Context, rule config.PermissionRule) (string, error) {
	others := otherLists(rule.List)
	actions := []ui.PickItem{{Label: "Remove"}}
	for _, l := range others {
		actions = append(actions, ui.PickItem{Label: moveToLabel + string(l)})
	}
	ai, ok, err := r.pick(ctx, "Rule "+ruleLabel(rule), actions)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if ai == 0 {
		return r.removeRule(ctx, rule)
	}
	return r.moveRule(rule, others[ai-1])
}

// pickRuleMove asks which list to move the rule to and moves it there.
func (r *Router) pickRuleMove(ctx context.Context, rule config.PermissionRule) (string, error) {
	others := otherLists(rule.List)
	ti, ok, err := r.pick(ctx, "Move "+ui.TermSafe(rule.Prefix)+" to", listItems(others))
	if err != nil || !ok {
		return pickCancelled, err
	}
	return r.moveRule(rule, others[ti])
}

// removeRule asks first, removes the rule and says which one went.
func (r *Router) removeRule(ctx context.Context, rule config.PermissionRule) (string, error) {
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
		items[i] = ui.PickItem{Label: m, Note: perms.ModeDoes(m), Current: m == cur}
	}
	idx, ok, err := r.pick(ctx, "Permission mode", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if r.opts.AgreeToMode != nil {
		if yes, err := r.opts.AgreeToMode(ctx, modes[idx]); err != nil || !yes {
			return pickCancelled, err
		}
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
