package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const (
	webRows      = 120 // sessions in the list of the page
	webOfProject = 30  // saved conversations of one project
	webEvery     = 600 * time.Millisecond

	openInTerminal = "It is open in a terminal on the computer. Type /bg there, and it can be answered here."
)

// webSessions is what kode web shows and does: the background sessions of the registry, and the
// conversations that every project has saved. The page has no way of its own into a session.
type webSessions struct {
	*supervisor
	clean *eventScrubber
	log   func(string)

	mu       sync.Mutex
	projects map[string]savedTalks // by the path of their database
}

// savedTalks are the conversations in the database of a project, as it was at stamp.
type savedTalks struct {
	stamp string
	talks []memory.SessionSummary
}

func newWebSessions(home string, log func(string)) (*webSessions, error) {
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithDotEnvPath(filepath.Join(home, ".env")))
	if err != nil {
		return nil, err
	}
	return &webSessions{supervisor: newSupervisor(home), clean: newEventScrubber(cfg), log: log, projects: map[string]savedTalks{}}, nil
}

// savedMark comes before the id of a conversation that no background session has.
const savedMark = "saved-"

// List implements web.Sessions.
func (w *webSessions) List(ctx context.Context) ([]web.Row, error) {
	out := []web.Row{}
	listed := map[string]bool{}
	if !w.store.Empty() {
		rows, err := w.store.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			listed[row.SessionID] = true
			one := w.row(row)
			if row.InTurn || row.State == fleet.Queued {
				if one.Waiting, err = w.store.Pending(ctx, row.ID); err != nil {
					return nil, err
				}
			}
			out = append(out, one)
		}
	}
	for db, saved := range w.saved(ctx) {
		for _, sum := range saved {
			if listed[sum.ID] {
				continue
			}
			row := web.Row{ID: savedMark + sum.ID, Title: w.clean.Clean(oneLine(sum.Title)), Place: folderName(sum.CWD), State: web.RowDone, When: sum.UpdatedAt.UnixMilli()}
			if config.IsLocked(filepath.Join(filepath.Dir(db), "open", sum.ID)) {
				row.Only = openInTerminal
			}
			out = append(out, row)
		}
	}
	slices.SortStableFunc(out, func(a, b web.Row) int { return cmp.Compare(b.When, a.When) })
	return out[:min(len(out), webRows)], nil
}

func folderName(dir string) string { return filepath.Base(cmp.Or(dir, "/")) }

func (w *webSessions) row(row fleet.Session) web.Row {
	out := web.Row{ID: row.ID, Title: cmp.Or(row.Name, row.Prompt, row.ID), Place: folderName(row.Origin), Now: row.Summary, When: row.Updated.UnixMilli(), Mode: row.Mode}
	if row.Branch != "" {
		out.Place += " · " + row.Branch
	}
	switch row.State {
	case fleet.NeedsInput:
		out.State = web.RowAsks
	case fleet.Working, fleet.Queued:
		out.State = web.RowWorks
	case fleet.Failed:
		out.State = web.RowWrong
	case fleet.Stopped:
		out.State = map[bool]string{true: web.RowDone, false: web.RowWrong}[row.Summary == "stopped by you"]
	default:
		out.State = web.RowDone
	}
	if openElsewhere(row) {
		out.Only = openInTerminal
	}
	return out
}

// saved returns the newest conversations of every project, by the path of its database. One
// that has not changed since the last time is not read again.
func (w *webSessions) saved(ctx context.Context) map[string][]memory.SessionSummary {
	paths, err := filepath.Glob(filepath.Join(w.home, "projects", "*", "state.db"))
	if err != nil {
		return nil
	}
	out := map[string][]memory.SessionSummary{}
	for _, path := range paths {
		stamp := ""
		for _, file := range []string{path, path + "-wal"} {
			if info, err := os.Stat(file); err == nil {
				stamp += fmt.Sprintf("%d %d ", info.ModTime().UnixNano(), info.Size())
			}
		}
		w.mu.Lock()
		known := w.projects[path]
		w.mu.Unlock()
		if known.stamp != stamp {
			err := w.withTalks(path, func(s *memory.SessionStore) (err error) {
				known.talks, err = s.ListRecent(ctx, webOfProject)
				return err
			})
			if err != nil {
				continue // made by another version, say; its sessions show where that one runs
			}
			known.stamp = stamp
			w.mu.Lock()
			w.projects[path] = known
			w.mu.Unlock()
		}
		out[path] = known.talks
	}
	return out
}

// withTalks opens the conversations of a project for do.
func (w *webSessions) withTalks(path string, do func(*memory.SessionStore) error) error {
	db := sqlite.NewLazy(path, allStateMigrations())
	return errors.Join(do(memory.NewSessionStore(db)), db.Close())
}

// findSaved returns the saved conversation id and the database that has it.
func (w *webSessions) findSaved(ctx context.Context, id string) (sum memory.SessionSummary, db string, err error) {
	id = strings.TrimPrefix(id, savedMark)
	for db, saved := range w.saved(ctx) {
		for _, sum := range saved {
			if sum.ID == id {
				return sum, db, nil
			}
		}
	}
	return sum, "", fleet.ErrNotFound
}

// Folders implements web.Sessions: the folders of the sessions that the user trusts, as nobody
// can be asked about another one here.
func (w *webSessions) Folders(ctx context.Context) ([]web.Folder, error) {
	var dirs []string
	add := func(dir string) {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if !w.store.Empty() {
		rows, err := w.store.List(ctx)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(rows, func(a, b fleet.Session) int { return b.Updated.Compare(a.Updated) })
		for _, row := range rows {
			add(row.Origin)
		}
	}
	var saved []memory.SessionSummary
	for _, some := range w.saved(ctx) {
		saved = append(saved, some...)
	}
	slices.SortStableFunc(saved, func(a, b memory.SessionSummary) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	for _, sum := range saved {
		add(sum.CWD)
	}
	out := []web.Folder{}
	for _, dir := range dirs {
		ws, err := config.ResolveWorkspace(dir, w.home)
		if err != nil || filepath.Dir(filepath.Dir(ws.CWD)) == filepath.Join(w.home, "worktrees") {
			continue // it is gone, or the place of one session
		}
		if trusted, err := config.IsWorkspaceTrusted(ws); err == nil && trusted {
			out = append(out, web.Folder{Path: dir, Name: folderName(dir)})
		}
	}
	return out, nil
}

// Follow implements web.Sessions: a session that runs tells what happens, and of any other the
// saved conversation is read whenever it is another one.
func (w *webSessions) Follow(ctx context.Context, id string, feed *fleet.Feed) {
	seen := ""
	for ctx.Err() == nil {
		if !strings.HasPrefix(id, savedMark) {
			row, err := w.store.Find(ctx, id)
			if errors.Is(err, fleet.ErrNotFound) {
				feed.SetStatus(sessionStatus{State: "gone", Summary: "This session is not there any more."})
				return
			}
			if err == nil && row.Alive {
				if err := fleet.Watch(ctx, row, feed, func() { /* the feed says what it has */ }); errors.Is(err, fleet.ErrLost) {
					seen = ""
					continue
				}
			}
		}
		if now, err := w.showSaved(ctx, id, feed, seen); err == nil {
			seen = now
		} else if ctx.Err() == nil && seen != err.Error() {
			seen = err.Error()
			w.log("read the conversation " + id + ": " + seen)
		}
		select {
		case <-ctx.Done():
		case <-time.After(webEvery):
		}
	}
}

// showSaved brings feed up to the saved conversation, unless that is what it was as seen says.
func (w *webSessions) showSaved(ctx context.Context, id string, feed *fleet.Feed, seen string) (now string, err error) {
	var db, cwd, transcript string
	status := sessionStatus{State: fleet.Completed}
	if strings.HasPrefix(id, savedMark) {
		sum, at, err := w.findSaved(ctx, id)
		if err != nil {
			return "", err
		}
		db, cwd, transcript = at, sum.CWD, sum.ID
	} else {
		row, err := w.store.Find(ctx, id)
		if err != nil {
			return "", err
		}
		cwd, transcript = cmp.Or(row.CWD, row.Origin), row.SessionID
		ws, err := config.ResolveWorkspace(cwd, w.home)
		if err != nil {
			return "", err
		}
		db = ws.StateDBPath
		status = sessionStatus{State: row.State, Waiting: row.Waiting, Summary: row.Summary, Mode: row.Mode, InTurn: row.InTurn}
	}
	feed.SetStatus(status)
	err = w.withTalks(db, func(s *memory.SessionStore) error {
		revision, err := s.Revision(ctx, transcript)
		if errors.Is(err, memory.ErrSessionNotFound) {
			return nil // nothing is saved yet
		}
		if now = fmt.Sprint(transcript, revision); err != nil || now == seen {
			return err
		}
		history, err := s.History(ctx, cwd, transcript)
		if err == nil {
			feed.Sync(entriesOf(history, w.clean, plainToolLabel))
		}
		return err
	})
	return now, err
}

// plainToolLabel names a tool call by what it is about. Every screen of the page uses it,
// whether the session runs or not, so that a step keeps its words.
func plainToolLabel(name, args string) string {
	var in map[string]any
	_ = json.Unmarshal([]byte(args), &in) // one that was cut off has no words
	for _, key := range []string{"path", "command", "pattern", "query", "url", "description", "name", "text", "id"} {
		if text, ok := in[key].(string); ok && strings.TrimSpace(text) != "" {
			return name + ": " + oneLine(text)
		}
	}
	return name + ": "
}

// Send implements web.Sessions. A conversation that no session has gets one, whose id is
// returned.
func (w *webSessions) Send(ctx context.Context, id string, m web.Message) (string, error) {
	row, err := w.session(ctx, id)
	if err != nil {
		return "", err
	}
	if openElsewhere(row) {
		return "", web.RefusedError{Why: openInTerminal}
	}
	if err := w.setMode(ctx, &row, m.Mode); err != nil {
		return "", err
	}
	images, err := webImages(m.Images)
	if err != nil {
		return "", err
	}
	if err := w.store.Send(ctx, row.ID, fleet.Message{Text: m.Text, Images: images}); err != nil {
		return "", err
	}
	// It is kept from here on, and arrives once.
	if _, err := w.run(ctx, row.ID); err != nil {
		w.log(fmt.Sprintf("start %s: %v", row.Name, err))
	}
	return row.ID, nil
}

// session returns the background session id, and makes one for a saved conversation.
func (w *webSessions) session(ctx context.Context, id string) (fleet.Session, error) {
	if !strings.HasPrefix(id, savedMark) {
		return w.store.Find(ctx, id)
	}
	sum, db, err := w.findSaved(ctx, id)
	if err != nil {
		return fleet.Session{}, err
	}
	if row, there, err := w.store.OfTranscript(ctx, sum.ID); err != nil || there {
		return row, err
	}
	if config.IsLocked(filepath.Join(filepath.Dir(db), "open", sum.ID)) {
		return fleet.Session{}, web.RefusedError{Why: openInTerminal}
	}
	opts := cliOptions{HomeDir: w.home, CWD: sum.CWD, PermissionMode: string(agent.ModeDefault)}
	a, err := newApp(opts)
	if err != nil {
		return fleet.Session{}, err
	}
	defer func() { _ = a.Close() }()
	if err := w.trust(ctx, a); err != nil {
		return fleet.Session{}, notTrusted(err)
	}
	v := &fleetView{supervisor: w.supervisor, app: a, opts: opts}
	if _, err := v.bring(ctx, sum); err != nil {
		return fleet.Session{}, err
	}
	row, _, err := w.store.OfTranscript(ctx, sum.ID)
	return row, err
}

func notTrusted(err error) error {
	if errors.Is(err, notTrustedError{}) {
		return web.RefusedError{Why: "kode has not been told to trust this folder. Open kode in it once on the computer."}
	}
	return err
}

// webModes are those that the page can choose. Bypass is not one of them.
var webModes = []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModePlan, agent.ModeAuto}

// setMode gives a session the mode that the user has chosen on the page, "" for the one it has.
func (w *webSessions) setMode(ctx context.Context, row *fleet.Session, mode string) error {
	if mode == "" || mode == row.Mode {
		return nil
	}
	if !slices.Contains(webModes, agent.Mode(mode)) {
		return web.RefusedError{Why: "This mode cannot be chosen here."}
	}
	var launch launchSettings
	if err := json.Unmarshal(row.Launch, &launch); err != nil {
		return err
	}
	launch.Mode = agent.Mode(mode) // the user themselves says so, as with shift+tab
	raw, err := json.Marshal(launch)
	if err != nil {
		return err
	}
	if err := errors.Join(w.store.SetLaunch(ctx, row.ID, raw, row.Unwatched || agent.Mode(mode).GoesAlone()),
		w.store.SetSettings(ctx, row.ID, row.Provider, row.Model, row.Effort, mode)); err != nil {
		return err
	}
	row.Mode = mode
	if !row.Alive {
		return nil
	}
	if err := fleet.AskToSetMode(ctx, *row, mode); err != nil && !errors.Is(err, fleet.ErrNotRunning) {
		return err
	}
	return nil
}

// webImages makes pictures of what the page has sent, as those that are pasted are.
func webImages(raw [][]byte) ([]llm.Image, error) {
	var out []llm.Image
	for _, data := range raw {
		kind := llm.ImageMediaType(data)
		if kind == "" {
			return nil, web.RefusedError{Why: "kode reads PNG, JPEG, GIF and WebP pictures, and this is none (" + http.DetectContentType(data) + ")."}
		}
		out = append(out, llm.Image{MediaType: kind, Data: data})
	}
	return out, nil
}

// Stop implements web.Sessions.
func (w *webSessions) Stop(ctx context.Context, id string) error {
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return err
	}
	if err := fleet.AskToInterrupt(ctx, row); err != nil && !errors.Is(err, fleet.ErrNotRunning) {
		return err
	}
	return nil
}

// Start implements web.Sessions.
func (w *webSessions) Start(ctx context.Context, folder string, m web.Message) (string, error) {
	folders, err := w.Folders(ctx)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(folders, func(f web.Folder) bool { return f.Path == folder }) {
		return "", web.RefusedError{Why: "A session begins in a folder where kode was before."}
	}
	mode := cmp.Or(m.Mode, string(agent.ModeDefault))
	if !slices.Contains(webModes, agent.Mode(mode)) {
		return "", web.RefusedError{Why: "This mode cannot be chosen here."}
	}
	images, err := webImages(m.Images)
	if err != nil {
		return "", err
	}
	opts := cliOptions{CWD: folder, PermissionMode: mode}
	limits, err := w.startLimits(opts)
	if err != nil {
		return "", err
	}
	row, err := w.start(ctx, dispatch{opts: opts, limits: limits, prompt: m.Text, images: images})
	return row.ID, notTrusted(err)
}

// Rename implements web.Sessions.
func (w *webSessions) Rename(ctx context.Context, id, name string) error {
	name, err := memory.NewSessionName(name)
	if err != nil {
		return web.RefusedError{Why: err.Error()}
	}
	if !strings.HasPrefix(id, savedMark) {
		return w.store.Rename(ctx, id, name)
	}
	sum, db, err := w.findSaved(ctx, id)
	if err != nil {
		return err
	}
	return w.withTalks(db, func(s *memory.SessionStore) error { return s.Rename(ctx, sum.CWD, sum.ID, name) })
}

// End implements web.Sessions.
func (w *webSessions) End(ctx context.Context, id string) error {
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return err
	}
	_, err = w.stop(ctx, row)
	return err
}
