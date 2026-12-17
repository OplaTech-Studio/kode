package memory

import (
	"context"
	"errors"
	"time"
)

// Graph view limits. Every string in a Graph is a single line of at most the
// given number of runes; the caller still passes it through ui.TermSafe.
const (
	DefaultGraphNodes = 60
	MaxGraphNodes     = 500
	MaxGraphDepth     = 3
	MaxNodeNameRunes  = 120
	MaxRelationRunes  = 60
	MaxFactTextRunes  = 300
)

// ErrEntityNotFound is returned by a graph query whose focus entity does not exist.
var ErrEntityNotFound = errors.New("memory entity not found")

// GraphQuery selects a read-only view of the temporal memory graph.
//
// The project scope is the store itself: state.db lives in the per-repository
// state directory and its server mirror only ever holds the facts of the
// remote_repo_key the workspace trusts (a key change purges the mirror), which
// is the same scope memory_search reads.
type GraphQuery struct {
	// AsOf selects the facts valid at that instant: valid_from <= AsOf and
	// (invalidated_at IS NULL or invalidated_at > AsOf). The zero time selects
	// the current facts (invalidated_at IS NULL), as memory_search does.
	AsOf time.Time
	// IncludeInvalidated returns every fact regardless of AsOf, each with its
	// validity interval, for the timeline view.
	IncludeInvalidated bool
	// Origin keeps only local or only server facts; "" keeps both.
	Origin FactOrigin
	// MaxNodes keeps the top nodes by degree: 0 means DefaultGraphNodes and
	// values above MaxGraphNodes are capped.
	MaxNodes int
	// Search keeps the entities whose name or fact text matches, plus their
	// 1-hop neighbours. Matches rank before neighbours.
	Search string
	// FocusID (a GraphNode.ID) or FocusName (case-insensitive entity name)
	// selects an ego network of Depth hops (clamped to 1..MaxGraphDepth). The
	// focus node is always kept, nearer nodes rank first. FocusID wins when
	// both are set; Search is ignored when either is set.
	FocusID   string
	FocusName string
	Depth     int
}

// Graph is one snapshot of the memory graph. Nodes are ordered by rank
// (focus or search matches first, then degree desc, name asc, id), edges by
// valid_from then fact ID, so the same query over the same data lays out the
// same way.
type Graph struct {
	Nodes     []GraphNode
	Edges     []GraphEdge
	Truncated GraphTruncation
	// TimeRange spans every fact of the selected origin, independent of AsOf,
	// for the timeline slider; both ends are zero when there is no fact.
	TimeRange TimeRange
}

// GraphNode is one entity.
type GraphNode struct {
	// ID is the entity's stable store id as a string.
	ID   string
	Name string
	// Degree counts the selected facts touching the node (in the whole
	// selection, not only the edges shown).
	Degree int
	// Origins lists the origins of those facts, local before server.
	Origins []FactOrigin
	// FirstSeen and LastSeen bound the node's facts: the earliest valid_from
	// and the latest valid_from or invalidated_at.
	FirstSeen time.Time
	LastSeen  time.Time
}

// GraphEdge is one fact between two shown nodes.
type GraphEdge struct {
	ID       string
	From, To string
	Relation string
	// Fact is the fact text, or "subject relation object" when it has none.
	Fact          string
	ValidFrom     time.Time
	InvalidatedAt *time.Time
	Origin        FactOrigin
	// SupersededBy is the ID of the fact that replaced this one, when known
	// (local facts superseded through memory_upsert).
	SupersededBy string
}

// GraphTruncation counts what MaxNodes left out of the selection.
type GraphTruncation struct {
	Nodes int
	Edges int
}

// TimeRange is a closed time interval.
type TimeRange struct {
	From, To time.Time
}

// GraphReader is the read-only graph used by the /memory menu and graph views.
type GraphReader interface {
	Snapshot(ctx context.Context, q GraphQuery) (Graph, error)
	Stats(ctx context.Context) (GraphStats, error)
}

// MenuStats is the /memory menu summary.
type MenuStats struct {
	PinnedLines int
	Graph       GraphStats
}

// PinnedLoader reads MEMORY.md (*PinnedStore, or the /memory command's view of it).
type PinnedLoader interface {
	Load() (content string, lineCount int, err error)
}

// LoadMenuStats reads the MEMORY.md line count and the graph counts; either
// source may be nil when that memory layer is off. It never touches the network.
func LoadMenuStats(ctx context.Context, graph GraphReader, pinned PinnedLoader) (MenuStats, error) {
	var st MenuStats
	if pinned != nil {
		_, lines, err := pinned.Load()
		if err != nil {
			return MenuStats{}, err
		}
		st.PinnedLines = lines
	}
	if graph != nil {
		var err error
		if st.Graph, err = graph.Stats(ctx); err != nil {
			return MenuStats{}, err
		}
	}
	return st, nil
}
