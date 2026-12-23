package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// maxFactListLines bounds the facts /memory facts prints without a picker.
const maxFactListLines = 50

const memoryUsage = "usage: /memory, /memory graph [entity], /memory facts [query], /memory sync, /memory add <note>, or /memory clear"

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
		return r.clearPinned()
	case strings.HasPrefix(strings.ToLower(trimmed), "add "):
		return r.addPinned(trimmed[len("add "):])
	case strings.EqualFold(sub, "graph"):
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{FocusName: rest})
	case strings.EqualFold(sub, "facts"):
		return r.memoryFacts(ctx, rest)
	case strings.EqualFold(trimmed, "sync"):
		return r.memorySync(ctx)
	}
	return "", errors.New(memoryUsage)
}

func (r *Router) canPick() bool {
	return r.opts.Picker != nil && r.opts.Picker.CanAnswer()
}

// pinnedText is MEMORY.md as /memory has always shown it.
func (r *Router) pinnedText() (string, error) {
	content, lines, err := r.opts.PinnedMemory.Load()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "pinned memory: %s (%d/%d lines)\n", r.shortPath(r.opts.PinnedMemory.Path()), lines, memory.MaxPinnedLines)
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
	out, err := r.pinnedText()
	if err != nil || r.opts.MemoryGraph == nil {
		return out, err
	}
	st, err := r.opts.MemoryGraph.Stats(ctx)
	if err != nil {
		return out + "\nfacts: unavailable (" + ui.TermSafe(err.Error()) + ")", nil
	}
	return out + "\nfacts: " + factsNote(st) + " · sync: " + r.syncNote(st, time.Now()), nil
}

func (r *Router) clearPinned() (string, error) {
	if err := r.opts.PinnedMemory.Clear(); err != nil {
		return "", err
	}
	return "MEMORY.md cleared; " + memory.PinnedCacheNote, nil
}

func (r *Router) addPinned(note string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", errors.New("usage: /memory add <note>")
	}
	if !strings.HasPrefix(note, "- ") && !strings.HasPrefix(note, "#") {
		note = "- " + note
	}
	lines, err := r.opts.PinnedMemory.Append(note)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("added to MEMORY.md (%d/%d lines); %s", lines, memory.MaxPinnedLines, memory.PinnedCacheNote), nil
}

// factsNote is "N current · M from server · K superseded".
func factsNote(st memory.GraphStats) string {
	return fmt.Sprintf("%d current · %d from server · %d superseded", st.ActiveFacts, st.ServerFacts, st.InvalidatedFacts)
}

// syncNote is "memory-zone · in sync 5m ago · 2 pending", or "local only".
func (r *Router) syncNote(st memory.GraphStats, now time.Time) string {
	if r.opts.Config.Remote.Mode != "sync" {
		return "local only"
	}
	pulled := "never pulled"
	if !st.LastPull.IsZero() {
		pulled = "in sync " + relativeTime(st.LastPull, now)
	}
	return fmt.Sprintf("memory-zone · %s · %d pending", pulled, st.OutboxPending)
}

// memoryHub is the /memory menu. It reads local counts only, never the
// network.
func (r *Router) memoryHub(ctx context.Context) (string, error) {
	st, err := memory.LoadMenuStats(ctx, r.opts.MemoryGraph, r.opts.PinnedMemory)
	if err != nil {
		return "", err
	}
	items := memoryHubItems(st, r.syncNote(st.Graph, time.Now()))
	idx, ok, err := r.pick(ctx, "Memory", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch idx {
	case 0:
		return r.pinnedMenu(ctx, st.PinnedLines)
	case 1:
		return r.memoryFacts(ctx, "")
	case 2:
		return r.memoryGraph(ctx, ui.MemoryGraphQuery{})
	}
	return r.syncStatus(ctx, st.Graph)
}

func memoryHubItems(st memory.MenuStats, syncNote string) []ui.PickItem {
	return []ui.PickItem{
		{Label: "Pinned (MEMORY.md)", Note: fmt.Sprintf("%d/%d lines", st.PinnedLines, memory.MaxPinnedLines)},
		{Label: "Facts", Note: factsNote(st.Graph)},
		{Label: "Graph", Note: "3D overview · node explorer · timeline"},
		{Label: "Sync", Note: syncNote},
	}
}

// pinnedMenu shows MEMORY.md, or adds to or clears it as /memory add and
// /memory clear do.
func (r *Router) pinnedMenu(ctx context.Context, lines int) (string, error) {
	items := []ui.PickItem{
		{Label: "Show MEMORY.md"},
		{Label: "Add a note"},
		{Label: "Clear MEMORY.md"},
	}
	idx, ok, err := r.pick(ctx, fmt.Sprintf("Pinned memory · %d/%d lines", lines, memory.MaxPinnedLines), items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	switch idx {
	case 0:
		return r.pinnedText()
	case 1:
		note, ok, err := r.opts.Picker.AskLine(ctx, "Note for MEMORY.md", "")
		if cancelledByUser(err) || (err == nil && (!ok || strings.TrimSpace(note) == "")) {
			return pickCancelled, nil
		}
		if err != nil {
			return "", err
		}
		return r.addPinned(note)
	}
	yes, err := r.opts.Picker.Confirm(ctx, "Clear MEMORY.md? Every pinned line is removed.")
	if cancelledByUser(err) || (err == nil && !yes) {
		return pickCancelled, nil
	}
	if err != nil {
		return "", err
	}
	return r.clearPinned()
}

// memoryFacts lists the current facts, newest first, matching query when
// set; in a picker, Enter opens the graph explorer on the fact's subject.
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
	if words := strings.Fields(strings.ToLower(query)); len(words) > 0 {
		facts = slices.DeleteFunc(slices.Clone(facts), func(f memory.GraphEdge) bool {
			text := strings.ToLower(names[f.From] + " " + f.Relation + " " + names[f.To] + " " + f.Fact)
			return slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) })
		})
	}
	if len(facts) == 0 {
		if query != "" {
			return fmt.Sprintf("no current facts match %q", query), nil
		}
		return "no facts in memory yet; kode keeps one when the model calls memory_upsert", nil
	}
	facts = slices.Clone(facts)
	slices.SortStableFunc(facts, func(a, b memory.GraphEdge) int { return b.ValidFrom.Compare(a.ValidFrom) })
	more := ""
	if g.Truncated.Edges > 0 {
		more = fmt.Sprintf(" · %d more not listed (/memory facts <query> narrows)", g.Truncated.Edges)
	}

	if !r.canPick() {
		var b strings.Builder
		_, _ = fmt.Fprintf(&b, "%s%s", pluralWord(len(facts), "1 current fact", fmt.Sprintf("%d current facts", len(facts))), more)
		for i, f := range facts {
			if i == maxFactListLines {
				_, _ = fmt.Fprintf(&b, "\n  … %d more", len(facts)-i)
				break
			}
			_, _ = fmt.Fprintf(&b, "\n  %s  %s %s %s  [%s]", factDate(f), names[f.From], f.Relation, names[f.To], f.Origin)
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
	return r.memoryGraph(ctx, ui.MemoryGraphQuery{FocusID: facts[idx].From})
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
	const note = "the interactive graph needs the fullscreen renderer (/tui fullscreen)"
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

// memorySync is /memory sync: the sync counts, read locally.
func (r *Router) memorySync(ctx context.Context) (string, error) {
	var st memory.GraphStats
	if r.opts.MemoryGraph != nil {
		var err error
		if st, err = r.opts.MemoryGraph.Stats(ctx); err != nil {
			return "", err
		}
	}
	return r.syncStatus(ctx, st)
}

func (r *Router) syncStatus(ctx context.Context, st memory.GraphStats) (string, error) {
	if r.opts.Config.Remote.Mode != "sync" {
		return "memory sync: local only (remote.mode is local); facts stay on this machine\n" +
			"set remote.mode to sync in ~/.kode/config.yaml to share them through memory-zone; /doctor shows the memory setup", nil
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
	if key == "" {
		key = "unknown (no git remote)"
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "memory sync: memory-zone at %s\n", ui.TermSafe(redactURL(r.opts.Config.Remote.URL)))
	_, _ = fmt.Fprintf(&b, "  last pull: %s\n", pulled)
	_, _ = fmt.Fprintf(&b, "  pending: %s\n", pluralWord(st.OutboxPending, "1 outbox row", fmt.Sprintf("%d outbox rows", st.OutboxPending)))
	_, _ = fmt.Fprintf(&b, "  dead letters: %d\n", st.DeadLetter)
	_, _ = fmt.Fprintf(&b, "  remote key: %s\n", ui.TermSafe(key))
	if r.opts.IndexStatus != nil {
		if ist, err := r.opts.IndexStatus(ctx); err == nil && ist.RemoteUpload != "" {
			_, _ = fmt.Fprintf(&b, "  code index: %s\n", ui.TermSafe(ist.RemoteUpload))
		}
	}
	b.WriteString("/doctor checks the connection to the server")
	return b.String(), nil
}
