package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// maxFactListLines bounds the facts /memory facts prints without a picker.
const maxFactListLines = 50

const memoryUsage = "usage: /memory, /memory graph [entity], /memory facts [query], /memory sync, /memory connect [url], /memory disconnect, /memory add <note>, or /memory clear"

const folderCodeIndexNote = "the remote code index needs git; facts, conversations and plans sync as usual"

// errNoMemoryGraph is returned by the graph commands when the memory graph is off.
var errNoMemoryGraph = errors.New("the memory graph is not available in this session")

// handleMemory is /memory: a hub picker (Pinned, Facts, Graph, Sync) when
// someone can answer, MEMORY.md and a summary line otherwise, plus the
// shortcuts graph, facts, sync, add and clear.
func (r *Router) handleMemory(ctx context.Context, args string) (string, error) {
	if r.opts.PinnedMemory == nil {
		return "", errors.New("pinned memory store is not initialized")
	}
	trimmed := strings.TrimSpace(args)
	sub, rest, _ := strings.Cut(trimmed, " ")
	rest = strings.TrimSpace(rest)
	switch {
	case trimmed == "":
		if r.canPick() {
			return r.memoryHub(ctx)
		}
		return r.memoryText(ctx)
	case strings.EqualFold(trimmed, "clear"):
		return r.clearPinned(r.opts.PinnedMemory)
	case strings.HasPrefix(strings.ToLower(trimmed), "add "):
		return r.addPinned(ctx, r.opts.PinnedMemory, trimmed[len("add "):])
	case strings.EqualFold(sub, "graph"):
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{FocusName: rest})
	case strings.EqualFold(sub, "facts"):
		return r.memoryFacts(ctx, rest)
	case strings.EqualFold(trimmed, "sync"):
		return r.memorySync(ctx)
	case strings.EqualFold(sub, "connect"):
		return r.connectMemoryZone(ctx, rest)
	case strings.EqualFold(trimmed, "disconnect"):
		return r.disconnectMemoryZone(ctx)
	}
	return "", errors.New(memoryUsage)
}

func (r *Router) canPick() bool {
	return r.opts.Picker != nil && r.opts.Picker.CanAnswer()
}

// pinnedText is a MEMORY.md as /memory has always shown it.
func (r *Router) pinnedText(store PinnedMemoryStore) (string, error) {
	content, lines, err := store.Load()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "pinned memory: %s (%d/%d lines)\n", r.shortPath(store.Path()), lines, memory.MaxPinnedLines)
	if lines == 0 {
		b.WriteString("  (empty)\n")
	} else {
		for ln := range strings.SplitSeq(strings.TrimRight(ui.TermSafe(content), "\n"), "\n") {
			b.WriteString("  " + ln + "\n")
		}
	}
	b.WriteString(memory.PinnedCacheNote)
	return b.String(), nil
}

// memoryText is /memory without a picker: MEMORY.md, then one line of graph
// and sync counts when the memory graph is on.
func (r *Router) memoryText(ctx context.Context) (string, error) {
	out, err := r.pinnedText(r.opts.PinnedMemory)
	if err == nil && r.userLines() > 0 {
		var user string
		user, err = r.pinnedText(r.opts.UserMemory)
		out = user + "\n\n" + out
	}
	if err != nil || r.opts.MemoryGraph == nil {
		return out, err
	}
	st, err := r.opts.MemoryGraph.Stats(ctx)
	if err != nil {
		return out + "\nfacts: unavailable (" + ui.TermSafe(err.Error()) + ")", nil
	}
	summary := out + "\nfacts: " + factsNote(st) + " · sync: " + r.syncNote(ctx, st, time.Now())
	if r.config().Remote.Mode == "sync" && r.opts.MemoryKey != nil && remotesync.IsFolderKey(r.opts.MemoryKey(ctx)) {
		summary += "\ncode index: " + folderCodeIndexNote
	}
	return summary, nil
}

// userLines is how much is kept about the user for every project.
func (r *Router) userLines() int {
	if r.opts.UserMemory == nil {
		return 0
	}
	_, lines, err := r.opts.UserMemory.Load()
	if err != nil {
		return 0
	}
	return lines
}

func (r *Router) clearPinned(store PinnedMemoryStore) (string, error) {
	if err := store.Clear(); err != nil {
		return "", err
	}
	r.userMemoryChanged(store)
	return r.storeName(store) + " cleared; " + memory.PinnedCacheNote, nil
}

// storeName is what the user knows a MEMORY.md by.
func (r *Router) storeName(store PinnedMemoryStore) string {
	if store == r.opts.UserMemory {
		return r.shortPath(store.Path())
	}
	return "MEMORY.md"
}

func (r *Router) userMemoryChanged(store PinnedMemoryStore) {
	if store == r.opts.UserMemory && r.opts.OnUserMemory != nil {
		r.opts.OnUserMemory()
	}
}

func (r *Router) addPinned(ctx context.Context, store PinnedMemoryStore, note string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", errors.New("usage: /memory add <note>")
	}
	if note = memory.PinnedLine(note); !strings.HasPrefix(note, "- ") && !strings.HasPrefix(note, "#") {
		note = "- " + note
	}
	lines, err := store.Append(note)
	if err != nil {
		return "", err
	}
	r.userMemoryChanged(store)
	added := fmt.Sprintf("added to %s (%d/%d lines); ", r.storeName(store), lines, memory.MaxPinnedLines)
	if r.opts.TellNote != nil {
		if store != r.opts.UserMemory { // of that one each turn hears by itself
			r.opts.TellNote(note)
		}
		added += "kode knows it from your next message on, and in every later session"
	} else {
		added += memory.PinnedCacheNote
	}
	if store != r.opts.PinnedMemory || r.opts.ShareNote == nil || r.config().Remote.Mode != "sync" || strings.HasPrefix(note, "#") {
		return added, nil
	}
	if err := r.opts.ShareNote(ctx, strings.TrimPrefix(note, "- ")); err != nil {
		return added + "\nMemory Zone does not have it yet: " + ui.TermSafe(err.Error()), nil
	}
	return added + "\nyour other machines get it through Memory Zone", nil
}

// factsNote is "N current · M from server · K superseded".
func factsNote(st memory.GraphStats) string {
	return fmt.Sprintf("%d current · %d from server · %d superseded", st.ActiveFacts, st.ServerFacts, st.InvalidatedFacts)
}

// syncNote is "Memory Zone · in sync 5m ago · 2 pending", or "local only".
func (r *Router) syncNote(ctx context.Context, st memory.GraphStats, now time.Time) string {
	if r.config().Remote.Mode != "sync" {
		return "local only"
	}
	pulled := "nothing from it yet"
	if !st.LastPull.IsZero() {
		pulled = "last change " + relativeTime(st.LastPull, now)
	}
	if r.opts.SyncFails != nil && r.opts.SyncFails(ctx) {
		pulled = "not connected"
	}
	note := fmt.Sprintf("Memory Zone · %s · %d pending", pulled, max(st.OutboxPending, st.LocalOnly))
	if st.OutboxFailed > 0 {
		note += fmt.Sprintf(" · %d failed at the server", st.OutboxFailed)
	}
	return note
}

// memoryHub is the /memory menu. It reads local counts only, never the
// network.
func (r *Router) memoryHub(ctx context.Context) (string, error) {
	st, err := memory.LoadMenuStats(ctx, r.opts.MemoryGraph, r.opts.PinnedMemory)
	if err != nil {
		return "", err
	}
	items := memoryHubItems(st, r.userLines(), r.syncNote(ctx, st.Graph, time.Now()))
	idx, ok, err := r.pick(ctx, "Memory", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch idx {
	case 0:
		return r.pinnedMenu(ctx, r.opts.PinnedMemory, "Pinned memory", st.PinnedLines)
	case 1:
		return r.memoryFacts(ctx, "")
	case 2:
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{})
	case 4:
		return r.pinnedMenu(ctx, r.opts.UserMemory, "What you want in every project", r.userLines())
	}
	return r.syncMenu(ctx, st.Graph)
}

func memoryHubItems(st memory.MenuStats, userLines int, syncNote string) []ui.PickItem {
	return []ui.PickItem{
		{Label: "Pinned (MEMORY.md)", Note: fmt.Sprintf("%d/%d lines", st.PinnedLines, memory.MaxPinnedLines)},
		{Label: "Facts", Note: factsNote(st.Graph)},
		{Label: "Graph", Note: "3D overview · node explorer · timeline"},
		{Label: "Sync", Note: syncNote},
		{Label: "In every project", Note: fmt.Sprintf("%d %s about how you like it", userLines, textutil.Plural(userLines, "line", "lines"))},
	}
}

// pinnedMenu shows MEMORY.md, or adds to or clears it as /memory add and
// /memory clear do.
func (r *Router) pinnedMenu(ctx context.Context, store PinnedMemoryStore, title string, lines int) (string, error) {
	if store == nil {
		return "", errors.New("nothing is kept for every project here")
	}
	items := []ui.PickItem{
		{Label: "Show " + r.storeName(store)},
		{Label: "Add a note"},
		{Label: "Clear " + r.storeName(store)},
	}
	idx, ok, err := r.pick(ctx, fmt.Sprintf("%s · %d/%d lines", title, lines, memory.MaxPinnedLines), items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch idx {
	case 0:
		return r.pinnedText(store)
	case 1:
		note, ok, err := r.opts.Picker.AskLine(ctx, "Note for "+r.storeName(store), "")
		if cancelledByUser(err) || (err == nil && (!ok || strings.TrimSpace(note) == "")) {
			return pickCancelled, nil
		}
		if err != nil {
			return "", err
		}
		return r.addPinned(ctx, store, note)
	}
	yes, err := r.opts.Picker.Confirm(ctx, "Clear "+r.storeName(store)+"? Every pinned line is removed.")
	if cancelledByUser(err) || (err == nil && !yes) {
		return pickCancelled, nil
	}
	if err != nil {
		return "", err
	}
	return r.clearPinned(store)
}

// memoryFacts lists the current facts, newest first, matching query when
// set; in a picker, Enter offers to show the fact in the graph or to take it back.
func (r *Router) memoryFacts(ctx context.Context, query string) (string, error) {
	if r.opts.MemoryGraph == nil {
		return "", errNoMemoryGraph
	}
	g, err := r.opts.MemoryGraph.Snapshot(ctx, memory.GraphQuery{Search: query, MaxNodes: memory.MaxGraphNodes})
	if err != nil {
		return "", err
	}
	names := make(map[string]string, len(g.Nodes))
	for _, n := range g.Nodes {
		names[n.ID] = n.Name
	}
	// The search also returns the matches' neighbours and the facts among
	// them; only the facts that mention every word are listed.
	facts := g.Edges
	if query = strings.TrimSpace(query); query != "" {
		facts = slices.DeleteFunc(slices.Clone(facts), func(f memory.GraphEdge) bool {
			return !memory.HasWords(names[f.From]+" "+f.Relation+" "+names[f.To]+" "+f.Fact, query)
		})
	}
	if len(facts) == 0 {
		if query != "" {
			return fmt.Sprintf("no current facts match %q", query), nil
		}
		if _, notes, err := r.opts.PinnedMemory.Load(); err == nil && notes > 0 {
			return "no facts yet: kode keeps them by itself as it works. What you noted yourself is in MEMORY.md, which /memory shows", nil
		}
		return "no facts yet: kode keeps them by itself as it works, and /memory add notes one of yours", nil
	}
	facts = slices.Clone(facts)
	slices.SortStableFunc(facts, func(a, b memory.GraphEdge) int { return b.ValidFrom.Compare(a.ValidFrom) })
	more := ""
	if g.Truncated.Edges > 0 {
		more = fmt.Sprintf(" · %d more not listed (/memory facts <query> narrows)", g.Truncated.Edges)
	}

	if !r.canPick() {
		var b strings.Builder
		_, _ = fmt.Fprintf(&b, "%s%s", textutil.Plural(len(facts), "1 current fact", fmt.Sprintf("%d current facts", len(facts))), more)
		for i, f := range facts {
			if i == maxFactListLines {
				_, _ = fmt.Fprintf(&b, "\n  … %d more", len(facts)-i)
				break
			}
			_, _ = fmt.Fprintf(&b, "\n  %s  %s %s %s  [%s]", factDate(f), ui.TermSafe(names[f.From]), ui.TermSafe(f.Relation), ui.TermSafe(names[f.To]), f.Origin)
		}
		return b.String(), nil
	}

	items := make([]ui.PickItem, len(facts))
	for i, f := range facts {
		items[i] = ui.PickItem{Detail: factDate(f), Label: names[f.From] + " " + f.Relation + " " + names[f.To], Note: string(f.Origin)}
	}
	title := fmt.Sprintf("Facts · %d current%s", len(facts), more)
	idx, ok, err := r.pick(ctx, title, items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	fact := facts[idx]
	if r.opts.ForgetFact == nil {
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{FocusID: fact.From})
	}
	act, ok, err := r.pick(ctx, ui.TermSafe(items[idx].Label), []ui.PickItem{
		{Label: "Show it in the graph", Note: ui.ClipOneLine(fact.Fact, 80)},
		{Label: "It is not true any more", Note: "no agent recalls it from now on; its history stays"},
	})
	switch {
	case err != nil || !ok:
		return pickCancelled, err
	case act == 0:
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{FocusID: fact.From})
	}
	if err := r.opts.ForgetFact(ctx, fact.ID); err != nil {
		return "", err
	}
	return "forgotten: " + ui.TermSafe(items[idx].Label), nil
}

func factDate(f memory.GraphEdge) string {
	if f.ValidFrom.IsZero() {
		return "unknown"
	}
	return f.ValidFrom.Local().Format(time.DateOnly)
}

// memoryGraph shows the graph: the interactive view in fullscreen, a still
// frame otherwise.
func (r *Router) memoryGraph(ctx context.Context, q ui.MemoryGraphQuery) (string, error) {
	if r.opts.MemoryGraph == nil {
		return "", errNoMemoryGraph
	}
	src := graphSource(r.opts.MemoryGraph)
	const note = "the interactive graph needs fullscreen (/tui fullscreen)"
	if r.opts.GraphView == nil {
		width := r.resultWidth()
		if width <= 0 {
			width = 80
		}
		lines, err := ui.MemoryGraphStill(ctx, ui.NewStyles(true), src, q, width, 20)
		if err != nil {
			return "", graphFocusErr(err, q)
		}
		return strings.Join(lines, "\n") + "\n" + note, nil
	}
	interactive, err := r.opts.GraphView.ShowMemoryGraph(ctx, src, q)
	if err != nil {
		return "", graphFocusErr(err, q)
	}
	if interactive {
		return "", nil
	}
	return note, nil
}

func graphFocusErr(err error, q ui.MemoryGraphQuery) error {
	if errors.Is(err, ui.ErrGraphFocus) && q.FocusName != "" {
		return fmt.Errorf("no memory entity named %q (/memory facts lists them)", q.FocusName)
	}
	return err
}

// graphSource adapts the memory graph to the view's queries.
func graphSource(gr memory.GraphReader) ui.MemoryGraphSource {
	return func(ctx context.Context, q ui.MemoryGraphQuery) (ui.MemoryGraph, error) {
		g, err := gr.Snapshot(ctx, memory.GraphQuery{
			AsOf:               q.AsOf,
			IncludeInvalidated: q.IncludeInvalidated,
			Origin:             memory.FactOrigin(q.Origin),
			Search:             q.Search,
			FocusID:            q.FocusID,
			FocusName:          q.FocusName,
			Depth:              q.Depth,
		})
		if errors.Is(err, memory.ErrEntityNotFound) {
			return ui.MemoryGraph{}, ui.ErrGraphFocus
		}
		if err != nil {
			return ui.MemoryGraph{}, err
		}
		out := ui.MemoryGraph{
			Nodes:       make([]ui.MemoryGraphNode, len(g.Nodes)),
			Facts:       make([]ui.MemoryGraphFact, len(g.Edges)),
			HiddenFacts: g.Truncated.Edges,
			From:        g.TimeRange.From,
			To:          g.TimeRange.To,
		}
		for i, n := range g.Nodes {
			out.Nodes[i] = ui.MemoryGraphNode{
				ID: n.ID, Name: n.Name, Degree: n.Degree,
				Local:  slices.Contains(n.Origins, memory.OriginLocal),
				Server: slices.Contains(n.Origins, memory.OriginServer),
			}
		}
		for i, e := range g.Edges {
			out.Facts[i] = ui.MemoryGraphFact{
				ID: e.ID, From: e.From, To: e.To, Relation: e.Relation, Text: e.Fact,
				ValidFrom: e.ValidFrom, InvalidatedAt: e.InvalidatedAt,
				Server: e.Origin == memory.OriginServer,
			}
		}
		return out, nil
	}
}

// memorySyncTimeout is how long /memory sync waits for the server.
const memorySyncTimeout = 20 * time.Second

// memorySync is /memory sync: a sync now, and what is where after it.
func (r *Router) memorySync(ctx context.Context) (string, error) {
	outcome := ""
	if r.opts.SyncMemory != nil && r.config().Remote.Mode == "sync" {
		syncCtx, cancel := context.WithTimeout(ctx, memorySyncTimeout)
		defer cancel()
		if err := r.opts.SyncMemory(syncCtx); err != nil {
			outcome = "not in sync: " + ui.TermSafe(err.Error())
		} else {
			outcome = "in sync"
		}
	}
	var st memory.GraphStats
	if r.opts.MemoryGraph != nil {
		var err error
		if st, err = r.opts.MemoryGraph.Stats(ctx); err != nil {
			return "", err
		}
	}
	return r.syncStatus(ctx, st, outcome)
}

func (r *Router) syncStatus(ctx context.Context, st memory.GraphStats, outcome string) (string, error) {
	if r.config().Remote.Mode != "sync" {
		return "memory sync: off, facts stay on this machine\n" +
			"/memory connect shares them with your other machines through a Memory Zone, a server of your own", nil
	}
	now := time.Now()
	pulled := "never"
	if !st.LastPull.IsZero() {
		pulled = relativeTime(st.LastPull, now) + " (" + st.LastPull.Local().Format(time.DateTime) + ")"
	}
	key := ""
	if r.opts.MemoryKey != nil {
		key = r.opts.MemoryKey(ctx)
	}
	project := key
	switch {
	case key == "":
		project = "unknown (no project key)"
	case remotesync.IsFolderKey(key):
		if name := remotesync.FolderName(cmp.Or(r.opts.Workspace.ProjectRoot, r.opts.Workspace.WorktreeRoot, r.opts.Workspace.CWD)); name != "" {
			project = name + " (" + key + ")"
		}
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "memory sync: Memory Zone at %s\n", ui.TermSafe(redactURL(r.config().Remote.URL)))
	if outcome != "" {
		_, _ = fmt.Fprintf(&b, "  %s\n", outcome)
	}
	_, _ = fmt.Fprintf(&b, "  facts: %d current, %d of them saved on this machine\n", st.ActiveFacts, st.LocalFacts)
	_, _ = fmt.Fprintf(&b, "  last change from the server: %s\n", pulled)
	_, _ = fmt.Fprintf(&b, "  waiting to be sent: %d\n", max(st.OutboxPending, st.LocalOnly))
	if st.OutboxTaken > 0 {
		_, _ = fmt.Fprintf(&b, "  taken by the server, not in its memory yet: %d\n", st.OutboxTaken)
	}
	if failed := st.ServerFailure(); failed != "" {
		_, _ = fmt.Fprintf(&b, "  %s; kode sends them again\n", ui.TermSafe(failed))
	}
	if st.DeadLetter > 0 {
		_, _ = fmt.Fprintf(&b, "  refused by the server for good: %d\n", st.DeadLetter)
	}
	_, _ = fmt.Fprintf(&b, "  project: %s\n", ui.TermSafe(project))
	if r.opts.MemoryProject != nil {
		if id := r.opts.MemoryProject(ctx); id != "" {
			_, _ = fmt.Fprintf(&b, "  its id for other clients of the server: %s\n", ui.TermSafe(id))
		}
	}
	if r.opts.SharesWork != nil {
		where := "only on this machine; /memory shares them"
		if r.opts.SharesWork(ctx) {
			where = "shared with your other machines"
		}
		_, _ = fmt.Fprintf(&b, "  conversations and plans: %s\n", where)
	}
	if remotesync.IsFolderKey(key) {
		b.WriteString("  code index: " + folderCodeIndexNote + "\n")
	} else if r.opts.IndexStatus != nil {
		if ist, err := r.opts.IndexStatus(ctx); err == nil && ist.RemoteUpload != "" {
			_, _ = fmt.Fprintf(&b, "  code index: %s\n", ui.TermSafe(ist.RemoteUpload))
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// syncMenu is the interactive /memory -> Sync submenu.
func (r *Router) syncMenu(ctx context.Context, st memory.GraphStats) (string, error) {
	rem := r.config().Remote
	if rem.Mode != "sync" {
		items := []ui.PickItem{
			{Label: "Connect to Memory Zone", Note: "save remote URL and API key"},
			{Label: "Show sync status"},
		}
		idx, ok, err := r.pick(ctx, "Memory sync · local only", items)
		if err != nil || !ok {
			return pickCancelled, err
		}
		if idx == 0 {
			return r.connectMemoryZone(ctx, "")
		}
		return r.syncStatus(ctx, st, "")
	}
	items := []ui.PickItem{
		{Label: "Sync now", Note: r.syncNote(ctx, st, time.Now())},
		{Label: "Edit URL", Note: ui.URLHost(rem.URL)},
		{Label: "Replace API key", Note: remoteKeyStatus(rem)},
		{Label: "Disconnect (local only)"},
	}
	shares := r.opts.SharesWork != nil && r.opts.SharesWork(ctx)
	if r.opts.ShareWork != nil {
		items = append(items, shareItem(shares))
	}
	idx, ok, err := r.pick(ctx, "Memory sync · "+ui.TermSafe(ui.URLHost(rem.URL)), items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch idx {
	case 0:
		return r.memorySync(ctx)
	case 1:
		return r.connectMemoryZone(ctx, "")
	case 2:
		return r.replaceRemoteKey(ctx)
	case 4:
		return r.shareWork(ctx, !shares)
	default:
		return r.disconnectMemoryZone(ctx)
	}
}

func shareItem(shares bool) ui.PickItem {
	if shares {
		return ui.PickItem{Label: "Stop sharing conversations and plans", Note: "deletes those of this project on the server; they stay here"}
	}
	return ui.PickItem{Label: "Share conversations and plans", Note: "/resume and /artifacts show them on your other machines"}
}

func (r *Router) shareWork(ctx context.Context, on bool) (string, error) {
	if err := r.opts.ShareWork(ctx, on); err != nil {
		return "", err
	}
	if on {
		return "the conversations and plans of this project go to your other machines from now on", nil
	}
	return "the conversations and plans of this project stay on this machine; those on the server are being deleted", nil
}

func remoteKeyStatus(rem config.RemoteConfig) string {
	switch {
	case rem.APIKey.IsEmpty():
		return "no key"
	case strings.TrimSpace(rem.APIKeyEnv) != "":
		return "key from " + ui.TermSafe(rem.APIKeyEnv)
	}
	return "key set"
}

func remoteAPIKeyEnv(rem config.RemoteConfig) string {
	if env := strings.TrimSpace(rem.APIKeyEnv); env != "" {
		return env
	}
	return config.DefaultRemoteAPIKeyEnv
}

// checkUnaskedZone judges the server of a /memory connect where nobody can
// type its key: the saved key is only for the server it was saved for.
func checkUnaskedZone(cur config.RemoteConfig, remoteURL string) error {
	if remoteURL == "" {
		return errors.New("usage: /memory connect <url> (or run /memory connect in an interactive session)")
	}
	if err := config.CheckBaseURL(remoteURL); err != nil {
		return err
	}
	if !cur.APIKey.IsEmpty() && !config.SameOrigin(cur.URL, remoteURL) {
		return fmt.Errorf("%s holds the key of another server; run /memory connect in an interactive session to enter the one of %s",
			remoteAPIKeyEnv(cur), ui.TermSafe(ui.URLHost(remoteURL)))
	}
	return nil
}

// zoneAnswer is the server that the user wants to connect: its key when setKey is
// set, else the saved one stays. notes say what is in the way.
type zoneAnswer struct {
	url    string
	key    config.Secret
	setKey bool
	notes  []string
}

// askMemoryZone asks for what remoteURL leaves open; ok is false when the user
// cancelled.
func (r *Router) askMemoryZone(ctx context.Context, cur config.RemoteConfig, remoteURL string) (a zoneAnswer, ok bool, err error) {
	if remoteURL == "" {
		def := ""
		if cur.Mode == "sync" {
			def = cur.URL
		}
		if remoteURL, ok, err = r.askBaseURL(ctx, "Memory Zone URL", def); err != nil || !ok {
			return a, false, err
		}
	} else if err := config.CheckBaseURL(remoteURL); err != nil {
		return a, false, err
	}
	canKeep := !cur.APIKey.IsEmpty() && config.SameOrigin(cur.URL, remoteURL)
	key, kept, notes, ok, err := r.askEndpointKey(ctx, remoteURL, canKeep, r.opts.CheckRemote)
	if err != nil || !ok {
		return a, false, err
	}
	if key.IsEmpty() && r.opts.CheckRemote != nil {
		// The key that was kept, or none, has not been tried yet.
		tried := key
		if kept {
			tried = cur.APIKey
		}
		if res := r.opts.CheckRemote(ctx, remoteURL, tried); res != (ui.KeyCheck{}) {
			notes = append(notes, notConnected(res))
		}
	}
	dropKey := !canKeep && config.IsLoopbackURL(remoteURL) && !cur.APIKey.IsEmpty()
	return zoneAnswer{url: remoteURL, key: key, setKey: !kept && (!key.IsEmpty() || dropKey), notes: notes}, true, nil
}

// connectMemoryZone configures remote.mode=sync, remote.url and its API key in
// ~/.kode/config.yaml + ~/.kode/.env, then hot-reloads the live remote syncer.
func (r *Router) connectMemoryZone(ctx context.Context, rawURL string) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	cur := r.config().Remote
	if strings.TrimSpace(rawURL) == "" && r.canAsk() && r.opts.ProjectWaits != nil && r.opts.ProjectWaits(ctx) {
		if why := r.opts.ConnectProject(ctx); why != "" {
			return why, nil
		}
		return "connected to Memory Zone at " + ui.TermSafe(redactURL(cur.URL)), nil
	}
	envName := remoteAPIKeyEnv(cur)
	zone := zoneAnswer{url: config.CompleteURL(rawURL)}
	if r.canAsk() {
		var ok bool
		var err error
		if zone, ok, err = r.askMemoryZone(ctx, cur, zone.url); err != nil || !ok {
			return pickCancelled, err
		}
	} else if err := checkUnaskedZone(cur, zone.url); err != nil {
		return "", err
	}

	in := config.RemoteInput{
		Mode:      "sync",
		URL:       zone.url,
		APIKeyEnv: envName,
		SetKey:    zone.setKey,
		APIKey:    zone.key,
	}
	savedKeyEnv, err := config.SaveRemote(r.opts.Workspace.HomeDir, in)
	if err != nil {
		return "", err
	}
	note := r.savedNote("")
	if zone.setKey {
		note = r.keyNote(savedKeyEnv, zone.key)
	}
	reloadNotes, err := r.reloadRemote(in, cur.Mode, savedKeyEnv)
	if len(zone.notes) > 0 {
		zone.notes = append(zone.notes, "facts stay on this machine until it works · /memory sync tries now, /memory disconnect gives it up")
	} else if err == nil && r.opts.ConnectProject != nil {
		if why := r.opts.ConnectProject(ctx); why != "" {
			zone.notes = append(zone.notes, why)
		}
	}
	what := "connected to Memory Zone at "
	if len(zone.notes) > 0 {
		what = "saved, but not connected to Memory Zone at "
	}
	lines := append([]string{what + ui.TermSafe(redactURL(zone.url)) + note}, zone.notes...)
	if err != nil {
		return strings.Join(lines, "\n"), err
	}
	if len(zone.notes) > 0 { // what stands there says why it is not
		reloadNotes = slices.DeleteFunc(reloadNotes, func(n string) bool { return n == syncActive })
	}
	lines = append(lines, reloadNotes...)
	if !r.canAsk() && r.config().Remote.APIKey.IsEmpty() && !config.IsLoopbackURL(zone.url) {
		lines = append(lines, fmt.Sprintf("set %s in %s (or run /memory connect interactively) to authenticate",
			envName, r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env"))))
	}
	return strings.Join(lines, "\n"), nil
}

// notConnected says why a server did not take the key that is saved.
func notConnected(res ui.KeyCheck) string {
	if res.Rejected {
		return "it refused the key (" + ui.TermSafe(res.Detail) + "); run /memory connect again to type another"
	}
	return "it did not answer: " + ui.TermSafe(ui.FormatError(res.Detail))
}

// replaceRemoteKey replaces the stored API key for the connected memory-zone server.
func (r *Router) replaceRemoteKey(ctx context.Context) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	cur := r.config().Remote
	if cur.Mode != "sync" || strings.TrimSpace(cur.URL) == "" {
		return "memory sync is local only; run /memory connect first", nil
	}
	key, _, notes, ok, err := r.askEndpointKey(ctx, cur.URL, false, r.opts.CheckRemote)
	if err != nil || !ok {
		return pickCancelled, err
	}
	in := config.RemoteInput{
		Mode:      "sync",
		URL:       cur.URL,
		APIKeyEnv: remoteAPIKeyEnv(cur),
		SetKey:    true,
		APIKey:    key,
	}
	savedKeyEnv, err := config.SaveRemote(r.opts.Workspace.HomeDir, in)
	if err != nil {
		return "", err
	}
	what := "replaced Memory Zone API key"
	if key.IsEmpty() {
		what = "removed Memory Zone API key"
	}
	lines := append([]string{what + r.keyNote(savedKeyEnv, key)}, notes...)
	reloadNotes, err := r.reloadRemote(in, cur.Mode, savedKeyEnv)
	return strings.Join(append(lines, reloadNotes...), "\n"), err
}

// disconnectMemoryZone switches remote.mode back to local and optionally removes
// the remote API key from ~/.kode/.env when nothing else reads it.
func (r *Router) disconnectMemoryZone(ctx context.Context) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	cur := r.config().Remote
	if cur.Mode != "sync" {
		return "memory sync is already local only", nil
	}
	dropKey := false
	shared := ""
	envName := remoteAPIKeyEnv(cur)
	if r.canAsk() {
		yes, err := r.confirm(ctx, "disconnect from Memory Zone ("+ui.TermSafe(ui.URLHost(cur.URL))+") and switch to local only?")
		if err != nil || !yes {
			return pickCancelled, err
		}
		if slices.Contains(r.config().DotEnvKeys, envName) {
			if shared = config.RemoteKeyEnvUser(r.config(), envName); shared == "" {
				home := r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env"))
				idx, ok, err := r.pick(ctx, "Its key "+ui.TermSafe(envName)+" in "+home, []ui.PickItem{{Label: "Remove the key too"}, {Label: "Keep the key"}})
				if err != nil || !ok {
					return pickCancelled, err
				}
				dropKey = idx == 0
			}
		}
	}
	in := config.RemoteInput{Mode: "local", APIKeyEnv: envName, SetKey: dropKey}
	dropped, err := config.SaveRemote(r.opts.Workspace.HomeDir, in)
	if err != nil {
		return "", err
	}
	lines := []string{"disconnected from Memory Zone (local only)" + r.savedNote("")}
	switch {
	case dropKey && dropped != "":
		lines = append(lines, "removed "+dropped+" from "+r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env")))
	case shared != "":
		lines = append(lines, "kept "+ui.TermSafe(envName)+": "+ui.TermSafe(shared)+" reads it too")
	}
	reloadNotes, err := r.reloadRemote(in, cur.Mode, "")
	return strings.Join(append(lines, reloadNotes...), "\n"), err
}

const syncActive = "memory graph sync is now active"

func (r *Router) reloadRemote(in config.RemoteInput, prevMode, keyEnv string) ([]string, error) {
	if r.opts.Reload == nil {
		return []string{"the change applies from the next start"}, nil
	}
	cfg, err := r.opts.Reload()
	if err != nil {
		return nil, fmt.Errorf("saved, but reloading the config failed: %w", err)
	}
	r.SetConfig(cfg)
	dotEnv := r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env"))
	var notes []string
	if cfg.Remote.Mode != in.Mode {
		notes = append(notes, "KODE_REMOTE_MODE (environment or "+dotEnv+") overrides the saved remote.mode; this session uses "+ui.TermSafe(cfg.Remote.Mode))
	}
	if in.Mode == "sync" && !config.SameBaseURL(cfg.Remote.URL, in.URL) {
		notes = append(notes, "KODE_REMOTE_URL (environment or "+dotEnv+") overrides the saved remote.url; this session uses "+ui.TermSafe(redactURL(cfg.Remote.URL)))
	}
	if in.Mode == "sync" && in.SetKey && !in.APIKey.IsEmpty() && cfg.Remote.APIKey.Value() != in.APIKey.Value() {
		notes = append(notes, keyEnv+" is set in the environment and overrides the key saved in "+dotEnv)
	}
	if prevMode != cfg.Remote.Mode {
		if cfg.Remote.Mode == "sync" {
			notes = append(notes, syncActive)
		} else {
			notes = append(notes, "memory graph sync stopped; facts stay on this machine")
		}
	}
	return notes, nil
}
