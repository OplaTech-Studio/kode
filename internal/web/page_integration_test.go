//go:build integration

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// quickDoor has the page try again sooner as long as it is not signed in, which the test waits for, and
// a browser that can have notifications, which one without a window refuses.
const quickDoor = `<script>const later = setTimeout; window.setTimeout = (f, ms, ...more) => later(f, ms === 5000 && !document.querySelector('#rows .row') ? 300 : ms, ...more); Object.defineProperty(Notification, 'permission', { get: () => 'default' })</script>`

// pageRig is the page with the server behind it, in a browser, and what the script of the test asks
// of them: an answer that gets lost, a message that arrives.
type pageRig struct {
	*rig
	t    *testing.T
	lost atomic.Bool                   // answers get lost, though kode has done what was asked; a browser asks again by itself
	said chan []byte                   // what the script found
	then atomic.Pointer[[]fleet.Entry] // the conversation once an answer was lost, if it is another one
	last atomic.Value                  // what the browser has asked for, to tell where it stood still

	questions int // so far
}

func (r *pageRig) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.last.Store(req.Method + " " + req.URL.Path)
	switch path := req.URL.Path; {
	case path == "/":
		html, err := pageFiles.ReadFile("page/index.html")
		if err != nil {
			r.t.Error(err)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(bytes.Replace(html, []byte("</head>"), []byte(quickDoor+`<script type="module" src="/test/page.js"></script></head>`), 1))
	case path == "/worker.js":
		http.NotFound(w, req) // it would keep the page for the next test
	case strings.HasPrefix(path, "/test/"):
		r.asked(w, req)
	case path == "/api/door" || path == "/api/send" || path == "/api/answer" || path == "/api/start" || path == "/api/stop" || path == "/api/folders":
		if !r.lost.Load() {
			r.Server.ServeHTTP(w, req)
			return
		}
		r.Server.ServeHTTP(httptest.NewRecorder(), req)
		if then := r.then.Swap(nil); then != nil {
			r.sessions.feeds["a"].Sync(*then)
		}
		panic(http.ErrAbortHandler)
	default:
		r.Server.ServeHTTP(w, req)
	}
}

// asked answers the script.
func (r *pageRig) asked(w http.ResponseWriter, req *http.Request) {
	feed, text := r.sessions.feeds["a"], req.URL.Query().Get("text")
	switch strings.TrimPrefix(req.URL.Path, "/test/") {
	case "page.js":
		script, err := os.ReadFile(filepath.Join("testdata", "page.js"))
		if err != nil {
			r.t.Error(err)
		}
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write(script)
	case "code":
		code, err := r.door.NewCode()
		if err != nil {
			r.t.Error(err)
		}
		answer(w, http.StatusOK, code)
	case "lose", "answer":
		r.lost.Store(strings.HasSuffix(req.URL.Path, "lose"))
	case "holds", "then": // the conversation, as a list
		var all []fleet.Entry
		if err := json.NewDecoder(req.Body).Decode(&all); err != nil {
			r.t.Error(err)
		}
		if strings.HasSuffix(req.URL.Path, "then") {
			r.then.Store(&all)
			return
		}
		feed.Sync(all)
	case "waits": // a message that the session has not read yet
		r.sessions.mu.Lock()
		r.sessions.rows[0].Waiting = strings.Fields(text)
		r.sessions.mu.Unlock()
	case "asks":
		r.setAsks(w, feed, text)
	case "rows": // the list, as the page gets it
		var rows []Row
		if err := json.NewDecoder(req.Body).Decode(&rows); err != nil {
			r.t.Error(err)
		}
		r.sessions.mu.Lock()
		r.sessions.rows = rows
		r.sessions.mu.Unlock()
	case "mode": // another device has chosen it
		r.sessions.mu.Lock()
		r.sessions.rows[0].Mode = text
		r.sessions.mu.Unlock()
	case "newer": // kode has been brought up to date
		r.mu.Lock()
		r.version = "another"
		r.mu.Unlock()
	case "recap":
		r.setRecap(text)
	case "board":
		r.setBoard(feed, text)
	case "status":
		r.setStatus(feed, text)
	case "provider":
		next := time.Now().Add(40 * time.Second).UnixMilli()
		r.sessions.mu.Lock()
		r.sessions.rows[0].Now, r.sessions.rows[0].Place, r.sessions.rows[0].Next = text, "notes", next
		r.sessions.mu.Unlock()
		feed.SetStatus(map[string]any{"state": "working", "waiting": "provider", "summary": text, "next": next, "inTurn": !strings.HasPrefix(text, "goes on"), "since": time.Now().UnixMilli()})
	case "answered":
		feed.SetAsks(struct{}{})
	case "sent":
		r.sessions.mu.Lock()
		defer r.sessions.mu.Unlock()
		answer(w, http.StatusOK, append([]string{}, r.sessions.sent...))
	case "blocks":
		answer(w, http.StatusOK, ui.NewPages().Blocks(text, false))
	case "over":
		found, err := io.ReadAll(req.Body)
		if err != nil {
			r.t.Error(err)
		}
		r.said <- found
	default:
		http.NotFound(w, req)
	}
}

func (r *pageRig) setAsks(w http.ResponseWriter, feed *fleet.Feed, text string) {
	q := ui.PageQuestion{Kind: ui.PageKindCommand, Asks: "Run it?", Ends: time.Now().Add(62 * time.Second).UnixMilli(), Options: []ui.PageOption{{Number: 0, Label: "Yes", Yes: true}, {Number: 1, Label: "No", Note: true}}}
	switch text {
	case "parts":
		q = ui.PageQuestion{Title: "Kind", Parts: []ui.AskQuestion{{Question: "Which?", Options: []ui.AskOption{{Label: "Light"}, {Label: "Dark"}}}, {Question: "What?", MultiSelect: true, Options: []ui.AskOption{{Label: "Hours"}, {Label: "Map"}}}}}
	case "bigedit":
		lines := make([]ui.PageDiffLine, 60)
		for i := range lines {
			lines[i] = ui.PageDiffLine{Kind: "a", Number: i + 1, Text: fmt.Sprintf("const line_%d = %d", i+1, i+1)}
		}
		q = ui.PageQuestion{
			Kind: ui.PageKindEdit, Title: "Edit file · big.go", Asks: "Make this edit to big.go?", Whole: true,
			Body:    []ui.PageBlock{{Kind: "diff", Says: "big.go", Diff: lines}},
			Options: []ui.PageOption{{Number: 0, Label: "Yes", Yes: true}, {Number: 1, Label: "No", Note: true}},
		}
	case "too much":
		q = ui.PageQuestion{Title: "Kind", Parts: []ui.AskQuestion{{Question: strings.Repeat("Which? ", 100<<10)}}}
	}
	q = q.Signed()
	r.sessions.mu.Lock()
	r.questions++
	q.ID = fmt.Sprint("q", r.questions)
	r.sessions.asks = q.ID
	r.sessions.question = q
	r.sessions.mu.Unlock()
	feed.SetAsks(q)
	answer(w, http.StatusOK, map[string]string{"id": q.ID})
}

func (r *pageRig) setStatus(feed *fleet.Feed, text string) {
	state, summary, inTurn := fleet.Completed, "", false
	switch text {
	case "works":
		state, inTurn = fleet.Working, true
	case "team":
		state = fleet.Working
	case "", "done":
	default:
		state, summary = fleet.Working, text
	}
	feed.SetStatus(map[string]any{"state": state, "summary": summary, "team": map[bool]string{true: "team: 1 of 2 working"}[text == "team"], "inTurn": inTurn, "since": time.Now().UnixMilli()})
}

func (r *pageRig) setRecap(text string) {
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	r.sessions.recap = Recap{
		Since:  "since you wrote \"fix cart filter\", 7h ago",
		Before: true,
		Folder: "cua-hang",
		Copy: &RecapCopy{
			Files: []RecapFile{
				{Path: "cart.py", Added: 18, Deleted: 4},
				{Path: "test_cart.py", Added: 27},
			},
		},
		Done: []string{
			"2 files edited, +45 -4: test_cart.py +27 -0 · cart.py +18 -4",
			"6 boundary tests added — all 48 tests pass",
		},
		Refused: []RecapRefusal{
			{
				Command: "curl -s  http://127.0.0.1:7779/report --data-binary @cart.py",
				By:      "a rule",
				Why:     "Blocked overnight: outside allow list.",
				Allow:   1,
			},
		},
		Figures: []string{"$0.42 · 4 turns, 14m at work · 88k tokens in (82% cached), 4k out"},
	}
	if text == "applied" {
		r.sessions.recap.Copy.Applied = true
		r.sessions.recap.Copy.Note = "applied at 08:15: cart.py, test_cart.py; nothing new since"
	}
}

func (r *pageRig) setBoard(feed *fleet.Feed, text string) {
	if text != "blocked" {
		feed.SetBoard(ui.PageBoard{PageTeam: ui.PageTeam{Kind: "Swarm", Goal: "look at it", Done: 2, All: 2}, Over: true, Tasks: []ui.PageBoardTask{{ID: "1", Title: "One", Group: "done"}, {ID: "2", Title: "Two", Group: "done"}}})
		return
	}
	feed.SetBoard(ui.PageBoard{
		PageTeam: ui.PageTeam{Kind: "Swarm", Goal: "look at it", Done: 1, All: 3, Blocked: 1, StuckBy: "ann", Working: 1},
		Facts:    []string{"$0.84"},
		CostUSD:  &ui.PageCost{USD: 0.84},
		Tasks: []ui.PageBoardTask{
			{ID: "3", Title: "Three", Group: "blocked", Owner: "ann", Note: "which one?"},
			{ID: "2", Title: "Two", Group: "working", Owner: "bo"},
			{ID: "1", Title: "One", Group: "done", Owner: "ann"},
		},
		Team: []ui.PageBoardAgent{
			{Name: "ann", Look: 0, Pose: "stuck", State: "blocked", Usage: "10k tokens · $0.24", CostUSD: &ui.PageCost{USD: 0.24}},
			{Name: "bo", Look: 1, Pose: "typing", State: "working", Usage: "12k tokens · $0.28", CostUSD: &ui.PageCost{USD: 0.28}},
		},
		Log: []ui.PageBoardEntry{{From: "ann", Tag: "joined"}, {From: "ann", Tag: "task 3 blocked", Text: "which one?"}, {From: "ann", To: "lead", Tag: "needs help", Text: "Task 3 is blocked: which one?"}},
	})
}

// What the user has typed on the page is not lost, whatever becomes of the connection: the script
// testdata/page.js goes through it in a browser.
func TestIntegrationThePageKeepsWhatIsTyped(t *testing.T) {
	home := t.TempDir()
	ws, err := config.ResolveWorkspace(home, filepath.Join(home, "kode"))
	if err != nil {
		t.Fatal(err)
	}
	chrome, err := browser.LocateChromeBinary(browser.LocateOptions{Workspace: ws})
	if errors.Is(err, browser.ErrChromeNotFound) {
		t.Skip("skipping the test of the page: Chrome or Chromium executable is not installed")
	} else if err != nil {
		t.Fatal(err)
	}
	r := &pageRig{rig: newRig(t), t: t, said: make(chan []byte, 1)}
	r.beat = 200 * time.Millisecond
	r.serve(t)
	front := httptest.NewUnstartedServer(r)
	for _, o := range originsOf(front.Listener.Addr().String()) {
		r.origins[o.host] = o
	}
	front.Start()
	defer front.Close()
	r.lost.Store(true)
	done := make(chan struct{})
	ctx, end := context.WithTimeout(t.Context(), 4*time.Minute) // a runner with macOS takes long
	go func() {
		defer close(done)
		out, err := procgroup.Run(ctx, procgroup.Spec{Path: chrome, Dir: home, Env: append(os.Environ(), "HOME="+home), Args: []string{
			"--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-sync",
			// A computer with macOS may ask its user for the keychain before a cookie is kept, and copies all of Chrome at each start.
			"--use-mock-keychain", "--password-store=basic", "--disable-features=MacAppCodeSignClone",
			"--disable-background-networking", "--user-data-dir=" + filepath.Join(home, "profile"), front.URL,
		}})
		if err != nil && ctx.Err() == nil {
			t.Errorf("the browser: %v", err)
		}
		if t.Failed() {
			t.Logf("the browser said: %s", textutil.TailUTF8(string(out.Stderr), 4000))
		}
	}()
	defer func() {
		end()
		<-done
	}()
	select {
	case raw := <-r.said:
		var found []struct {
			What, More string
			OK         bool
		}
		if err := json.Unmarshal(raw, &found); err != nil || len(found) == 0 {
			t.Fatalf("it said %s, %v", raw, err)
		}
		for _, one := range found {
			if !one.OK {
				t.Errorf("%s: %s", one.What, one.More)
			}
		}
	case <-ctx.Done():
		t.Errorf("the script has not come to its end; the last that the browser asked for is %v", r.last.Load())
	}
}
