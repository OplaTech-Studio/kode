package sqlitegraph

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// maxDetailReadRunes bounds how much fact text one edge row carries out of
// SQLite; the result is cut to memory.MaxFactTextRunes after cleaning.
const maxDetailReadRunes = 4 * memory.MaxFactTextRunes

// Snapshot returns a read-only view of the memory graph selected by q.
//
// Everything runs in one read-only (deferred) transaction, so in WAL mode it
// reads a consistent snapshot without taking the write lock. One sequential
// scan of mem_relations reads the integer endpoints and timestamps of the
// facts of the selected origin; validity, degrees, the time range, search
// neighbours, the ego walk and the top-N cut are computed from it in memory.
// The other statements are bounded lookups: the search seeds (FTS and entity
// names), the names of the ranked nodes, and the kept edges by primary key.
// Nothing is queried per node or per edge.
func (g *Graph) Snapshot(ctx context.Context, q memory.GraphQuery) (memory.Graph, error) {
	switch q.Origin {
	case "", memory.OriginLocal, memory.OriginServer:
	default:
		return memory.Graph{}, fmt.Errorf("unknown fact origin %q", q.Origin)
	}
	limit := q.MaxNodes
	if limit <= 0 {
		limit = memory.DefaultGraphNodes
	}
	limit = min(limit, memory.MaxGraphNodes)

	db, err := g.db(ctx)
	if err != nil {
		return memory.Graph{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return memory.Graph{}, fmt.Errorf("begin graph snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	sc, err := scanFacts(ctx, tx, q)
	if err != nil {
		return memory.Graph{}, err
	}
	out := memory.Graph{TimeRange: sc.timeRange()}

	cand, err := sc.candidates(ctx, tx, q)
	if err != nil {
		return memory.Graph{}, err
	}
	if len(cand) == 0 {
		return out, tx.Commit()
	}
	kept, err := rankNodes(ctx, tx, sc, cand, limit)
	if err != nil {
		return memory.Graph{}, err
	}

	keptSet := make(map[int64]bool, len(kept))
	for _, n := range kept {
		keptSet[n.id] = true
		out.Nodes = append(out.Nodes, n.node(sc.nodes[n.id]))
	}
	var rows []int64
	candEdges := 0
	for _, e := range sc.edges {
		if _, ok := cand[e.s]; !ok {
			continue
		}
		if _, ok := cand[e.o]; !ok {
			continue
		}
		candEdges++
		if keptSet[e.s] && keptSet[e.o] {
			rows = append(rows, e.row)
		}
	}
	if out.Edges, err = queryEdgesByRow(ctx, tx, rows); err != nil {
		return memory.Graph{}, err
	}
	out.Truncated = memory.GraphTruncation{Nodes: len(cand) - len(kept), Edges: candEdges - len(out.Edges)}
	if err := tx.Commit(); err != nil {
		return memory.Graph{}, fmt.Errorf("end graph snapshot tx: %w", err)
	}
	return out, nil
}

// timeKey is a stored timestamp in a fixed-width UTC form
// ("2006-01-02T15:04:05.000000000") whose byte order is time order. Stored
// RFC 3339 text cannot be compared as is: "05Z" sorts after "05.5Z".
type timeKey [29]byte

const timeKeyLayout = "2006-01-02T15:04:05.000000000"

// storedTimeKey converts the RFC3339Nano UTC text this package writes without
// allocating; any other form goes through a full parse.
func storedTimeKey(raw []byte) timeKey {
	n := len(raw)
	if n < 20 || n > 30 || raw[10] != 'T' || raw[n-1] != 'Z' || (n > 20 && (raw[19] != '.' || n == 21 || !allDigits(raw[20:n-1]))) {
		return timeKeyOf(memory.ParseStoredTime(string(raw)))
	}
	var k timeKey
	copy(k[:19], raw[:19])
	k[19] = '.'
	for i := 20; i < len(k); i++ {
		k[i] = '0'
	}
	if n > 20 {
		copy(k[20:], raw[20:n-1])
	}
	return k
}

func allDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func timeKeyOf(t time.Time) timeKey {
	var k timeKey
	copy(k[:], t.UTC().Format(timeKeyLayout))
	return k
}

func (k timeKey) time() time.Time {
	t, err := time.Parse(timeKeyLayout, string(k[:]))
	if err != nil {
		return time.Time{}
	}
	return t
}

func (k timeKey) less(o timeKey) bool { return bytes.Compare(k[:], o[:]) < 0 }

type scannedEdge struct {
	row, s, o int64
}

type nodeAgg struct {
	degree, local, server int
	first, last           timeKey
}

// factScan holds the facts one query sees, read in rowid order.
type factScan struct {
	edges    []scannedEdge // facts valid for the query, ascending row
	nodes    map[int64]*nodeAgg
	min, max timeKey // over every fact of the origin, for the time range
	any      bool

	// Counts over every fact of the origin; active means invalidated_at IS NULL.
	total, active, activeServer int
}

func scanFacts(ctx context.Context, tx *sql.Tx, q memory.GraphQuery) (*factScan, error) {
	query, args := factScanQuery(q)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("scan graph facts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	filter := newFactTimeFilter(q)
	sc := &factScan{nodes: make(map[int64]*nodeAgg)}
	var e scannedEdge
	var server bool
	var validRaw, invalidRaw sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&e.row, &e.s, &e.o, &server, &validRaw, &invalidRaw); err != nil {
			return nil, fmt.Errorf("scan graph fact: %w", err)
		}
		valid := storedTimeKey(validRaw)
		last := valid
		if invalidRaw != nil {
			last = storedTimeKey(invalidRaw)
		}
		active := invalidRaw == nil
		sc.observeFact(valid, last, server, active)
		if !filter.includes(valid, last, active) {
			continue
		}
		sc.edges = append(sc.edges, e)
		sc.touch(e.s, server, valid, last)
		if e.o != e.s {
			sc.touch(e.o, server, valid, last)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate graph facts: %w", err)
	}
	return sc, nil
}

func factScanQuery(q memory.GraphQuery) (string, []any) {
	// NOT INDEXED keeps this a sequential table scan: the partial indexes on
	// active facts would turn it into one random row lookup per fact.
	query := `SELECT rowid_pk, subject_id, object_id, origin = 'server', valid_from, invalidated_at
		FROM mem_relations NOT INDEXED`
	var args []any
	if q.Origin != "" {
		query += ` WHERE origin = ?`
		args = append(args, string(q.Origin))
	}
	return query + ` ORDER BY rowid_pk;`, args
}

type factTimeFilter struct {
	includeInvalidated bool
	current            bool
	asOf               timeKey
}

func newFactTimeFilter(q memory.GraphQuery) factTimeFilter {
	return factTimeFilter{
		includeInvalidated: q.IncludeInvalidated,
		current:            q.AsOf.IsZero() && !q.IncludeInvalidated,
		asOf:               timeKeyOf(q.AsOf),
	}
}

func (f factTimeFilter) includes(valid, last timeKey, active bool) bool {
	switch {
	case f.includeInvalidated:
		return true
	case f.current:
		return active
	default:
		// Valid at t: valid_from <= t < invalidated_at. A fact superseded
		// at t is out at t and its replacement (valid_from = t) is in.
		return !f.asOf.less(valid) && (active || f.asOf.less(last))
	}
}

func (sc *factScan) observeFact(valid, last timeKey, server, active bool) {
	if !sc.any || valid.less(sc.min) {
		sc.min = valid
	}
	if !sc.any || sc.max.less(last) {
		sc.max = last
	}
	sc.any = true
	sc.total++
	if active {
		sc.active++
		if server {
			sc.activeServer++
		}
	}
}

func (sc *factScan) touch(id int64, server bool, first, last timeKey) {
	n := sc.nodes[id]
	if n == nil {
		n = &nodeAgg{first: first, last: last}
		sc.nodes[id] = n
	}
	n.degree++
	if server {
		n.server++
	} else {
		n.local++
	}
	if first.less(n.first) {
		n.first = first
	}
	if n.last.less(last) {
		n.last = last
	}
}

func (sc *factScan) timeRange() memory.TimeRange {
	if !sc.any {
		return memory.TimeRange{}
	}
	return memory.TimeRange{From: sc.min.time(), To: sc.max.time()}
}

// candidates returns the nodes q may show with their rank class (lower ranks
// first): every node with a fact, the search matches (0) and their neighbours
// (1), or the ego network by hop count.
func (sc *factScan) candidates(ctx context.Context, tx *sql.Tx, q memory.GraphQuery) (map[int64]int, error) {
	switch {
	case q.FocusID != "" || q.FocusName != "":
		focus, err := resolveFocus(ctx, tx, q)
		if err != nil {
			return nil, err
		}
		return sc.ego(focus, min(max(q.Depth, 1), memory.MaxGraphDepth)), nil
	case strings.TrimSpace(q.Search) != "":
		seeds, err := sc.searchSeeds(ctx, tx, q.Search)
		if err != nil {
			return nil, err
		}
		cand := make(map[int64]int, len(seeds)*4)
		for id := range seeds {
			cand[id] = 0
		}
		for _, e := range sc.edges {
			if seeds[e.s] && !seeds[e.o] {
				cand[e.o] = 1
			}
			if seeds[e.o] && !seeds[e.s] {
				cand[e.s] = 1
			}
		}
		return cand, nil
	default:
		cand := make(map[int64]int, len(sc.nodes))
		for id := range sc.nodes {
			cand[id] = 0
		}
		return cand, nil
	}
}

// ego walks the selected facts breadth-first from focus; the focus is kept
// even when it has no fact at the selected time.
func (sc *factScan) ego(focus int64, depth int) map[int64]int {
	cand := map[int64]int{focus: 0}
	frontier := map[int64]bool{focus: true}
	for hop := 1; hop <= depth && len(frontier) > 0; hop++ {
		next := make(map[int64]bool)
		visit := func(from, to int64) {
			if !frontier[from] {
				return
			}
			if _, seen := cand[to]; !seen {
				cand[to] = hop
				next[to] = true
			}
		}
		for _, e := range sc.edges {
			visit(e.s, e.o)
			visit(e.o, e.s)
		}
		frontier = next
	}
	return cand
}

// searchSeeds returns the entities matching search: by name (substring of any
// term) when they have a selected fact, and both endpoints of every selected
// fact whose relation or text matches in FTS. Entity names are not matched
// through FTS, so a fact about a matched entity does not make its other
// endpoint a match too.
func (sc *factScan) searchSeeds(ctx context.Context, tx *sql.Tx, search string) (map[int64]bool, error) {
	seeds := make(map[int64]bool)
	tokens := extractMemoryTokens(search)
	if len(tokens) == 0 {
		return seeds, nil
	}
	tokens = tokens[:min(len(tokens), 8)]
	likes := make([]string, len(tokens))
	args := make([]any, 0, len(tokens)+1)
	for i, tok := range tokens {
		likes[i] = `name LIKE ? ESCAPE '\'`
		args = append(args, "%"+memory.EscapeLike(tok)+"%")
	}
	args = append(args, "{relation detail} : ("+buildMemoryFTS5Query(tokens)+")")
	contains, containsArgs := factContains(memory.UnspacedTokens(tokens))
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT 0, id FROM mem_entities WHERE %s
		UNION ALL
		SELECT 1, rowid FROM mem_relations_fts WHERE mem_relations_fts MATCH ?
		UNION ALL
		SELECT 1, rowid_pk FROM mem_relations WHERE %s;`,
		strings.Join(likes, " OR "), contains), append(args, containsArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("query graph search seeds: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var isFact bool
		var id int64
		if err := rows.Scan(&isFact, &id); err != nil {
			return nil, fmt.Errorf("scan graph search seed: %w", err)
		}
		if !isFact {
			if sc.nodes[id] != nil {
				seeds[id] = true
			}
			continue
		}
		i, found := slices.BinarySearchFunc(sc.edges, id, func(e scannedEdge, row int64) int { return cmp.Compare(e.row, row) })
		if found {
			seeds[sc.edges[i].s] = true
			seeds[sc.edges[i].o] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate graph search seeds: %w", err)
	}
	return seeds, nil
}

func resolveFocus(ctx context.Context, tx *sql.Tx, q memory.GraphQuery) (int64, error) {
	var id int64
	var err error
	if q.FocusID != "" {
		parsed, pErr := strconv.ParseInt(strings.TrimSpace(q.FocusID), 10, 64)
		if pErr != nil {
			return 0, fmt.Errorf("%w: %q", memory.ErrEntityNotFound, q.FocusID)
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM mem_entities WHERE id = ?;`, parsed).Scan(&id)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT id FROM mem_entities WHERE name = ?;`,
			singleLineClean(q.FocusName)).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %q", memory.ErrEntityNotFound, q.FocusID+q.FocusName)
	}
	if err != nil {
		return 0, fmt.Errorf("resolve focus entity: %w", err)
	}
	return id, nil
}

type rankedNode struct {
	id     int64
	pri    int
	degree int
	name   string
}

func (n rankedNode) node(agg *nodeAgg) memory.GraphNode {
	out := memory.GraphNode{ID: strconv.FormatInt(n.id, 10), Name: clipLine(n.name, memory.MaxNodeNameRunes)}
	if agg == nil {
		return out
	}
	out.Degree = agg.degree
	if agg.local > 0 {
		out.Origins = append(out.Origins, memory.OriginLocal)
	}
	if agg.server > 0 {
		out.Origins = append(out.Origins, memory.OriginServer)
	}
	out.FirstSeen = agg.first.time()
	out.LastSeen = agg.last.time()
	return out
}

// rankNodes orders the candidates by rank class, degree desc, name
// (case-insensitive), id, and returns the first limit. Names are read only for
// the nodes that can make the cut: those ranked above it by class and degree
// and the whole tie group at the cut.
func rankNodes(ctx context.Context, tx *sql.Tx, sc *factScan, cand map[int64]int, limit int) ([]rankedNode, error) {
	all := make([]rankedNode, 0, len(cand))
	for id, pri := range cand {
		n := rankedNode{id: id, pri: pri}
		if agg := sc.nodes[id]; agg != nil {
			n.degree = agg.degree
		}
		all = append(all, n)
	}
	byClassDegree := func(a, b rankedNode) int {
		return cmp.Or(cmp.Compare(a.pri, b.pri), cmp.Compare(b.degree, a.degree))
	}
	slices.SortFunc(all, func(a, b rankedNode) int { return cmp.Or(byClassDegree(a, b), cmp.Compare(a.id, b.id)) })
	if len(all) > limit {
		end := limit
		for end < len(all) && byClassDegree(all[end], all[limit-1]) == 0 {
			end++
		}
		all = all[:end]
	}
	if err := loadNames(ctx, tx, all); err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b rankedNode) int {
		return cmp.Or(byClassDegree(a, b),
			cmp.Compare(strings.ToLower(a.name), strings.ToLower(b.name)),
			cmp.Compare(a.name, b.name),
			cmp.Compare(a.id, b.id))
	})
	return all[:min(limit, len(all))], nil
}

func loadNames(ctx context.Context, tx *sql.Tx, nodes []rankedNode) error {
	idx := make(map[int64]int, len(nodes))
	ids := make([]int64, len(nodes))
	for i, n := range nodes {
		idx[n.id] = i
		ids[i] = n.id
	}
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("encode graph node ids: %w", err)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id, name FROM mem_entities WHERE id IN (SELECT value FROM json_each(?));`, string(idsJSON))
	if err != nil {
		return fmt.Errorf("query graph node names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return fmt.Errorf("scan graph node name: %w", err)
		}
		if i, ok := idx[id]; ok {
			nodes[i].name = name
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate graph node names: %w", err)
	}
	return nil
}

// queryEdgesByRow reads the kept facts by primary key and orders them by
// valid_from, then fact ID.
func queryEdgesByRow(ctx context.Context, tx *sql.Tx, rowIDs []int64) ([]memory.GraphEdge, error) {
	if len(rowIDs) == 0 {
		return nil, nil
	}
	idsJSON, err := json.Marshal(rowIDs)
	if err != nil {
		return nil, fmt.Errorf("encode graph fact rows: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, subject_id, object_id, subject, relation, object, substr(detail, 1, ?),
		       origin, valid_from, invalidated_at, invalidation_reason
		FROM mem_relations WHERE rowid_pk IN (SELECT value FROM json_each(?));`,
		maxDetailReadRunes, string(idsJSON))
	if err != nil {
		return nil, fmt.Errorf("query graph edges: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type keyedEdge struct {
		valid timeKey
		edge  memory.GraphEdge
	}
	keyed := make([]keyedEdge, 0, len(rowIDs))
	for rows.Next() {
		var e memory.GraphEdge
		var subID, objID int64
		var subject, relation, object, detail, origin, validFrom, reason string
		var invalidated sql.NullString
		if err := rows.Scan(&e.ID, &subID, &objID, &subject, &relation, &object, &detail,
			&origin, &validFrom, &invalidated, &reason); err != nil {
			return nil, fmt.Errorf("scan graph edge: %w", err)
		}
		e.From = strconv.FormatInt(subID, 10)
		e.To = strconv.FormatInt(objID, 10)
		e.Relation = clipLine(relation, memory.MaxRelationRunes)
		if strings.TrimSpace(detail) == "" {
			detail = subject + " " + relation + " " + object
		}
		e.Fact = clipLine(detail, memory.MaxFactTextRunes)
		e.Origin = memory.FactOrigin(origin)
		valid := storedTimeKey([]byte(validFrom))
		e.ValidFrom = valid.time()
		if invalidated.Valid {
			t := storedTimeKey([]byte(invalidated.String)).time()
			e.InvalidatedAt = &t
		}
		if next, ok := strings.CutPrefix(reason, supersededByPrefix); ok {
			e.SupersededBy = clipLine(next, memory.MaxNodeNameRunes)
		}
		keyed = append(keyed, keyedEdge{valid: valid, edge: e})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate graph edges: %w", err)
	}
	slices.SortFunc(keyed, func(a, b keyedEdge) int {
		return cmp.Or(bytes.Compare(a.valid[:], b.valid[:]), cmp.Compare(a.edge.ID, b.edge.ID))
	})
	edges := make([]memory.GraphEdge, len(keyed))
	for i, k := range keyed {
		edges[i] = k.edge
	}
	return edges, nil
}

// clipLine folds s to one line and cuts it to at most maxRunes runes, ending
// in an ellipsis when it was cut.
func clipLine(s string, maxRunes int) string {
	s = singleLineClean(s)
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes-1 {
			return s[:i] + "…"
		}
		n++
	}
	return s
}
