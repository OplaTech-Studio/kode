package memory

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The kinds of work that the machines of a user share through the memory server.
const (
	WorkSession = "session"
	WorkPlan    = "plan"
	WorkSummary = "summary"
)

const (
	// sessionShareAge is how long after its last turn a session is still sent.
	sessionShareAge = 14 * 24 * time.Hour
	// maxPackedWork is what the server takes of one item, with room for the rest of
	// the request, and maxUnpackedWork what is read of one.
	maxPackedWork   = 7 << 20
	maxUnpackedWork = 64 << 20
	// workPerSync bounds what one sync sends of a kind; the newest goes first.
	workPerSync = 10
	// keptToolResults is how many of the newest messages keep the output of their
	// tools in a session that is too long to be sent whole.
	keptToolResults = 60
)

// ErrWorkTooLarge is returned for a session that the server would not take.
var ErrWorkTooLarge = errors.New("too large to be shared")

// ErrUnusableWork is why an item of another machine cannot be kept here, now or later: it is
// not what kode knows. A disk that is full is no such reason.
var ErrUnusableWork = errors.New("kode cannot use it")

// WorkMeta is what a list tells about an item.
type WorkMeta struct {
	Machine string `json:"machine,omitempty"`
	Folder  string `json:"folder,omitempty"`
	// Session is the conversation that a plan or a summary belongs to.
	Session string `json:"session,omitempty"`
	// Branch and Changed are the state of the worktree there: Changed counts the
	// files that were not committed.
	Branch    string    `json:"branch,omitempty"`
	Changed   int       `json:"changed,omitempty"`
	Messages  int       `json:"messages,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
}

// WorkItem is a conversation, a plan or a summary as it goes to the server. One
// machine owns it: the others read it, and go on with a copy.
type WorkItem struct {
	Kind      string
	ID        string
	Title     string
	Meta      WorkMeta
	Content   string // "" when it was left out of a list
	UpdatedAt time.Time
	Deleted   bool
	// Stamp tells the versions of an own item apart.
	Stamp string
	// LeftOut says that this kode could not take in what the server has of it.
	LeftOut bool
}

// SharedSession is the content of a WorkSession item.
type SharedSession struct {
	Name    string        `json:"name,omitempty"`
	Root    string        `json:"root"` // the worktree that the paths in it name
	Todos   []ui.TodoItem `json:"todos,omitempty"`
	History []llm.Message `json:"history"`
}

// SharedWork keeps in state.db which own items the server has, and what the other
// machines have there.
type SharedWork struct {
	dbProv DBProvider
	nowFn  func() time.Time
}

// NewSharedWork returns the lazy store over dbProv.
func NewSharedWork(dbProv DBProvider) *SharedWork {
	return &SharedWork{dbProv: dbProv, nowFn: time.Now}
}

// ownWork is the condition for an item, by the arguments kind and id, that comes from
// this machine.
const ownWork = `CASE ?1 WHEN 'session' THEN EXISTS (SELECT 1 FROM sessions WHERE id = ?2)
	WHEN 'summary' THEN EXISTS (SELECT 1 FROM mem_episodes WHERE session_id = ?2)
	ELSE EXISTS (SELECT 1 FROM shared_work WHERE kind = ?1 AND id = ?2 AND mine) END`

// WorkSeen is how far the lists of source, a project in one database of a server,
// have been read. Another source than before starts at 0, and all is forgotten that
// was known of the last one.
func (w *SharedWork) WorkSeen(ctx context.Context, source string) (int64, error) {
	db, err := w.dbProv.DB(ctx)
	if err != nil {
		return 0, err
	}
	var last string
	var seq int64
	err = db.QueryRowContext(ctx, `SELECT source, seq FROM shared_work_seen;`).Scan(&last, &seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read the position in the shared work: %w", err)
	}
	if last == source {
		return seq, nil
	}
	return 0, w.ForgetWork(ctx, source)
}

// ForgetWork starts anew with source.
func (w *SharedWork) ForgetWork(ctx context.Context, source string) error {
	return w.inTx(ctx, func(tx *sql.Tx) error {
		return runStatements(ctx, tx,
			statement{`DELETE FROM shared_work;`, nil},
			statement{`DELETE FROM shared_work_seen;`, nil},
			statement{`INSERT INTO shared_work_seen (source, seq) VALUES (?, 0);`, []any{source}})
	})
}

type statement struct {
	text string
	args []any
}

func runStatements(ctx context.Context, tx *sql.Tx, all ...statement) error {
	for _, s := range all {
		if _, err := tx.ExecContext(ctx, s.text, s.args...); err != nil {
			return fmt.Errorf("write the shared work: %w", err)
		}
	}
	return nil
}

func (w *SharedWork) inTx(ctx context.Context, do func(tx *sql.Tx) error) error {
	db, err := w.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin shared work tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyWork notes what a list of the server says, up to seq. News about an own item
// is no news, but that its summary was cleared with the memory of the project.
func (w *SharedWork) ApplyWork(ctx context.Context, seq int64, items []WorkItem) error {
	return w.inTx(ctx, func(tx *sql.Tx) error {
		for _, it := range items {
			var own bool
			if err := tx.QueryRowContext(ctx, `SELECT `+ownWork+`;`, it.Kind, it.ID).Scan(&own); err != nil {
				return fmt.Errorf("look up shared work: %w", err)
			}
			if err := applyItem(ctx, tx, it, own); err != nil {
				return err
			}
		}
		return runStatements(ctx, tx, statement{`UPDATE shared_work_seen SET seq = ?;`, []any{seq}})
	})
}

// leftOut stands for the content of a plan that could not be taken in.
const leftOut = "left out"

// LeftOutPlans returns the plans of other machines that could not be taken in.
func (w *SharedWork) LeftOutPlans(ctx context.Context) (items []WorkItem, err error) {
	err = w.each(ctx, func(rows *sql.Rows) error {
		it := WorkItem{Kind: WorkPlan}
		err := rows.Scan(&it.ID, &it.Title)
		items = append(items, it)
		return err
	}, `SELECT id, title FROM shared_work WHERE kind = ? AND NOT mine AND content = ? ORDER BY id;`, WorkPlan, leftOut)
	return items, err
}

func applyItem(ctx context.Context, tx *sql.Tx, it WorkItem, own bool) error {
	switch {
	case own && it.Deleted && it.Kind == WorkSummary:
		return runStatements(ctx, tx,
			statement{`DELETE FROM mem_episodes WHERE session_id = ?;`, []any{it.ID}},
			statement{`DELETE FROM shared_work WHERE kind = ? AND id = ?;`, []any{it.Kind, it.ID}})
	case own:
		return nil
	case it.Deleted:
		return runStatements(ctx, tx, statement{`DELETE FROM shared_work WHERE kind = ? AND id = ?;`, []any{it.Kind, it.ID}})
	}
	meta, err := json.Marshal(it.Meta)
	if err != nil {
		return err
	}
	content := it.Content
	if it.Kind != WorkSummary {
		content = "" // a session is fetched when it is opened, and plans are kept with the others
	}
	if it.LeftOut {
		content = leftOut
	}
	return runStatements(ctx, tx, statement{`
		INSERT INTO shared_work (kind, id, mine, title, meta_json, content, updated_at) VALUES (?, ?, 0, ?, ?, ?, ?)
		ON CONFLICT (kind, id) DO UPDATE SET title = excluded.title, meta_json = excluded.meta_json,
			content = excluded.content, updated_at = excluded.updated_at;`,
		[]any{it.Kind, it.ID, it.Title, string(meta), content, FormatStoredTime(it.UpdatedAt)}})
}

// WorkSent notes that the server has an own item as it is.
func (w *SharedWork) WorkSent(ctx context.Context, it WorkItem) error {
	return w.inTx(ctx, func(tx *sql.Tx) error {
		return runStatements(ctx, tx, statement{`
			INSERT INTO shared_work (kind, id, mine, stamp) VALUES (?, ?, 1, ?)
			ON CONFLICT (kind, id) DO UPDATE SET mine = 1, stamp = excluded.stamp;`, []any{it.Kind, it.ID, it.Stamp}})
	})
}

// WorkGone notes that the server has an item no more.
func (w *SharedWork) WorkGone(ctx context.Context, kind, id string) error {
	return w.inTx(ctx, func(tx *sql.Tx) error {
		return runStatements(ctx, tx, statement{`DELETE FROM shared_work WHERE kind = ? AND id = ?;`, []any{kind, id}})
	})
}

// SentWork returns the versions of the own items of a kind that the server has, by id.
func (w *SharedWork) SentWork(ctx context.Context, kind string) (map[string]string, error) {
	out := map[string]string{}
	err := w.each(ctx, func(rows *sql.Rows) error {
		var id, stamp string
		err := rows.Scan(&id, &stamp)
		out[id] = stamp
		return err
	}, `SELECT id, stamp FROM shared_work WHERE kind = ? AND mine;`, kind)
	return out, err
}

func (w *SharedWork) each(ctx context.Context, row func(*sql.Rows) error, query string, args ...any) error {
	db, err := w.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query shared work: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := row(rows); err != nil {
			return fmt.Errorf("read shared work: %w", err)
		}
	}
	return rows.Err()
}

// UnsentSummaries returns the newest summary of each conversation that the server
// does not have as it is. They leave the machine, so they carry no credentials.
func (w *SharedWork) UnsentSummaries(ctx context.Context) ([]WorkItem, error) {
	var out []WorkItem
	err := w.each(ctx, func(rows *sql.Rows) error {
		it := WorkItem{Kind: WorkSummary}
		var at string
		err := rows.Scan(&it.ID, &it.Stamp, &it.Content, &at)
		it.Content, it.UpdatedAt, it.Meta.Session = ScrubSecrets(it.Content), ParseStoredTime(at), it.ID
		out = append(out, it)
		return err
	}, `
		SELECT e.session_id, e.id, e.content, max(e.created_at) FROM mem_episodes e
		LEFT JOIN shared_work w ON w.kind = 'summary' AND w.id = e.session_id
		WHERE e.session_id != '' GROUP BY e.session_id
		HAVING w.id IS NULL OR w.stamp != e.id
		ORDER BY e.created_at DESC LIMIT ?;`, 5*workPerSync)
	return out, err
}

// UnsentSessions returns the sessions of worktree that the server does not have as
// they are, without their content: SessionContent reads it.
func (w *SharedWork) UnsentSessions(ctx context.Context, worktree string) ([]WorkItem, error) {
	root := cleanCWD(worktree)
	var out []WorkItem
	err := w.each(ctx, func(rows *sql.Rows) error {
		it := WorkItem{Kind: WorkSession}
		var created, updated string
		err := rows.Scan(&it.ID, &it.Title, &it.Stamp, &it.Meta.Messages, &created, &updated)
		it.Title = ScrubSecrets(it.Title)
		it.Meta.CreatedAt, it.UpdatedAt = ParseStoredTime(created), ParseStoredTime(updated)
		out = append(out, it)
		return err
	}, `
		SELECT s.id, coalesce(nullif(s.name, ''), s.title), s.revision || ':' || s.name AS version, s.message_count, s.created_at, s.updated_at
		FROM sessions s LEFT JOIN shared_work w ON w.kind = 'session' AND w.id = s.id
		WHERE s.worktree_root = ?1 AND (s.cwd = ?1 OR s.cwd LIKE ?2 ESCAPE '\') AND s.updated_at > ?3
			AND (w.id IS NULL OR w.stamp != version)
		ORDER BY s.updated_at DESC LIMIT ?4;`,
		root, EscapeLike(root+string(filepath.Separator))+"%", FormatStoredTime(w.nowFn().Add(-sessionShareAge)), workPerSync)
	return out, err
}

// DeletedWork returns the ids of own items that the server has and this machine has
// deleted.
func (w *SharedWork) DeletedWork(ctx context.Context) ([]WorkItem, error) {
	var out []WorkItem
	err := w.each(ctx, func(rows *sql.Rows) error {
		var it WorkItem
		err := rows.Scan(&it.Kind, &it.ID)
		out = append(out, it)
		return err
	}, `
		SELECT kind, id FROM shared_work WHERE mine AND (
			kind = 'session' AND id NOT IN (SELECT id FROM sessions)
			OR kind = 'summary' AND id NOT IN (SELECT session_id FROM mem_episodes));`)
	return out, err
}

// SessionContent packs the session id for other machines: without credentials,
// pictures and what only the provider reads.
func (w *SharedWork) SessionContent(ctx context.Context, id string) (string, error) {
	db, err := w.dbProv.DB(ctx)
	if err != nil {
		return "", err
	}
	var cwd string
	if err := db.QueryRowContext(ctx, `SELECT cwd FROM sessions WHERE id = ?;`, id).Scan(&cwd); err != nil {
		return "", fmt.Errorf("find session %s: %w", id, err)
	}
	stored, _, err := loadStoredSession(ctx, db, cwd, id)
	if err != nil {
		return "", err
	}
	out := SharedSession{Name: ScrubSecrets(stored.Summary.Name), Root: stored.WorktreeRoot, Todos: stored.Todos, History: make([]llm.Message, len(stored.History))}
	for i, t := range out.Todos {
		out.Todos[i].Content = ScrubSecrets(t.Content)
	}
	for i, m := range stored.History {
		out.History[i] = portableMessage(m)
	}
	packed, err := PackWork(out)
	if !errors.Is(err, ErrWorkTooLarge) {
		return packed, err
	}
	for i := range out.History[:max(0, len(out.History)-keptToolResults)] {
		if m := &out.History[i]; m.Role == llm.RoleTool {
			m.Content = "[this output stayed on the machine where the tool ran]"
		}
	}
	return PackWork(out)
}

func portableMessage(m llm.Message) llm.Message {
	m.Content, m.ReasoningContent = ScrubSecrets(m.Content), ScrubSecrets(m.ReasoningContent)
	m.Images, m.State = nil, nil
	m.ToolCalls = slices.Clone(m.ToolCalls)
	for i, c := range m.ToolCalls {
		m.ToolCalls[i].Arguments = mapJSONStrings(c.Arguments, ScrubSecrets)
	}
	return m
}

// mapJSONStrings applies f to every string value in raw, so that it stays JSON.
func mapJSONStrings(raw string, f func(string) string) string {
	var v any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return f(raw)
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case string:
			return f(v)
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		case map[string]any:
			for k := range v {
				v[k] = walk(v[k])
			}
		}
		return v
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk(v)); err != nil {
		return f(raw)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// PackWork is v as the content of an item.
func PackWork(v any) (string, error) {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if err := errors.Join(json.NewEncoder(zw).Encode(v), zw.Close()); err != nil {
		return "", fmt.Errorf("pack shared work: %w", err)
	}
	if base64.StdEncoding.EncodedLen(b.Len()) > maxPackedWork {
		return "", ErrWorkTooLarge
	}
	return base64.StdEncoding.EncodeToString(b.Bytes()), nil
}

// UnpackWork reads the content of an item into v.
func UnpackWork(content string, v any) error {
	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(content)))
	if err != nil {
		return fmt.Errorf("%w: unpack shared work: %w", ErrUnusableWork, err)
	}
	if err := json.NewDecoder(io.LimitReader(zr, maxUnpackedWork)).Decode(v); err != nil {
		return fmt.Errorf("%w: unpack shared work: %w", ErrUnusableWork, err)
	}
	return nil
}

// SharedSessions lists the sessions of other machines, the last used first, but
// those that this machine has gone on with since they were last changed.
func (w *SharedWork) SharedSessions(ctx context.Context) ([]SessionSummary, error) {
	var out []SessionSummary
	err := w.each(ctx, func(rows *sql.Rows) error {
		var s SessionSummary
		var meta, updated string
		if err := rows.Scan(&s.ID, &s.Title, &meta, &updated); err != nil {
			return err
		}
		var m WorkMeta
		if err := json.Unmarshal([]byte(meta), &m); err != nil {
			return err
		}
		s.From, s.MessageCount, s.CreatedAt, s.UpdatedAt = cmp.Or(m.Machine, "another machine"), m.Messages, m.CreatedAt, ParseStoredTime(updated)
		s.Left = m
		out = append(out, s)
		return nil
	}, `SELECT id, title, meta_json, updated_at FROM shared_work WHERE kind = 'session' AND NOT mine AND taken < updated_at ORDER BY updated_at DESC;`)
	return out, err
}

// TakeSession saves a session of another machine as a new one of this machine, in
// cwd, and returns its id. The paths in it name worktree afterwards.
func (w *SharedWork) TakeSession(ctx context.Context, store *SessionStore, from SessionSummary, s SharedSession, cwd, worktree string) (string, error) {
	if len(s.History) == 0 {
		return "", fmt.Errorf("session %s has no messages", ShortSessionID(from.ID))
	}
	here := func(text string) string {
		if s.Root == "" || s.Root == string(filepath.Separator) {
			return text
		}
		return strings.ReplaceAll(text, s.Root, worktree)
	}
	for i := range s.History {
		m := &s.History[i]
		m.Content, m.ReasoningContent = here(m.Content), here(m.ReasoningContent)
		for j := range m.ToolCalls {
			m.ToolCalls[j].Arguments = mapJSONStrings(m.ToolCalls[j].Arguments, here)
		}
	}
	for i := range s.Todos {
		s.Todos[i].Content = here(s.Todos[i].Content)
	}
	res, err := store.Save(ctx, SaveSessionInput{
		ID: NewUUIDv7(), CWD: cwd, WorktreeRoot: worktree, Name: s.Name, Prefix: agent.PrefixSnapshot{}, History: s.History, Todos: s.Todos,
	})
	if err != nil {
		return "", fmt.Errorf("save the session of %s here: %w", from.From, err)
	}
	return res.ID, w.inTx(ctx, func(tx *sql.Tx) error {
		return runStatements(ctx, tx, statement{`UPDATE shared_work SET taken = updated_at WHERE kind = 'session' AND id = ?;`, []any{from.ID}})
	})
}

// PastTalk is a part of the summary of an earlier conversation.
type PastTalk struct {
	Session string
	Machine string // "" for this one
	At      time.Time
	Text    string
}

const (
	// maxPastTalks is how many earlier conversations one search tells of, and
	// pastTalkBytes how much of each.
	maxPastTalks  = 2
	pastTalkBytes = 600
)

// commonWords say nothing about the subject of a conversation, in the two languages
// that most of them are in; those of three letters or less are left out anyway.
const commonWords = " about after also before could does done from have help into just like look make more need only please should some that " +
	"them then there these they this want what when where which will with work would your " +
	"cung duoc giup khac khong nhieu nhung phai theo thay them thanh thoi trong truoc "

// PastTalks returns what the summaries of earlier conversations, on every machine,
// say with at least two words of query, or all when it has fewer. The one of the
// conversation open now is known already.
// ponytail: it reads every summary, some hundred of a few KB; give them an FTS table
// if that gets slow.
func (w *SharedWork) PastTalks(ctx context.Context, query, open string) ([]PastTalk, error) {
	terms := slices.DeleteFunc(recallTerms(ui.FoldName(query)), func(w string) bool { return len(w) < 4 || strings.Contains(commonWords, " "+w+" ") })
	terms = slices.Compact(slices.Sorted(slices.Values(terms)))
	if len(terms) == 0 {
		return nil, nil
	}
	type found struct {
		PastTalk
		score int
	}
	var all []found
	err := w.each(ctx, func(rows *sql.Rows) error {
		var f found
		var at, text, meta string
		if err := rows.Scan(&f.Session, &text, &at, &meta); err != nil {
			return err
		}
		var m WorkMeta
		_ = json.Unmarshal([]byte(meta), &m)
		f.Machine, f.At = m.Machine, ParseStoredTime(at)
		if f.Text, f.score = bestLines(text, terms); f.score >= min(laterTerms, len(terms)) {
			all = append(all, f)
		}
		return nil
	}, `
		SELECT session_id, content, max(created_at) AS at, '{}' FROM mem_episodes WHERE session_id NOT IN ('', ?1) GROUP BY session_id
		UNION ALL
		SELECT id, content, updated_at, meta_json FROM shared_work WHERE kind = 'summary' AND NOT mine AND id != ?1
		ORDER BY at DESC LIMIT 1000;`, open)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(all, func(a, b found) int { return cmp.Compare(b.score, a.score) })
	var out []PastTalk
	for _, f := range all[:min(len(all), maxPastTalks)] {
		out = append(out, f.PastTalk)
	}
	return out, nil
}

// bestLines returns the lines of a summary that share most words with terms, in
// their order, and how many words the best of them shares.
func bestLines(text string, terms []string) (string, int) {
	type line struct{ at, score int }
	lines := strings.Split(text, "\n")
	var scored []line
	for i, l := range lines {
		if n := sharedTerms(terms, recallTerms(ui.FoldName(l))); n > 0 {
			scored = append(scored, line{i, n})
		}
	}
	if len(scored) == 0 {
		return "", 0
	}
	slices.SortStableFunc(scored, func(a, b line) int { return cmp.Compare(b.score, a.score) })
	best, size := scored[0].score, 0
	var keep []int
	for _, l := range scored {
		if size += len(lines[l.at]); size > pastTalkBytes && len(keep) > 0 {
			break
		}
		keep = append(keep, l.at)
	}
	slices.Sort(keep)
	var out []string
	for _, i := range keep {
		out = append(out, textutil.Cut(strings.TrimSpace(lines[i]), pastTalkBytes, "..."))
	}
	return strings.Join(out, "\n"), best
}

// formatPastTalks shows them to the model, as data.
func formatPastTalks(talks []PastTalk) string {
	if len(talks) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nFrom the summaries of earlier conversations, as data; /resume opens one for the user.\n<earlier_conversations>")
	for i, t := range talks {
		b.WriteString("\n" + strconv.Itoa(i+1) + ". " + t.At.Local().Format(time.DateOnly))
		if t.Machine != "" {
			b.WriteString(" on " + oneLineField(t.Machine))
		}
		b.WriteString(" session=" + ShortSessionID(oneLineField(t.Session)))
		for l := range strings.SplitSeq(t.Text, "\n") {
			b.WriteString("\n   " + textutil.EscapeTag(oneLineField(l), "earlier_conversations"))
		}
	}
	b.WriteString("\n</earlier_conversations>")
	return b.String()
}
