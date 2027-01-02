//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Two sessions, each a process of its own, work in many small pieces while everything
// around them goes wrong, one thing after another: a goal with a check, and a session that
// the user writes to. Nothing may be lost or done twice, and nothing may grow.
//
// KODE_ENDURANCE=8h has it go on for so long. What happens when follows from the seed and
// the number of the request, and not from the clock, so that a slow machine sees the same.

const (
	enduranceLength = "KODE_ENDURANCE"       // how long, as 2h
	enduranceStats  = "KODE_ENDURANCE_STATS" // the directory in which a session notes what it takes
	enduranceSeed   = 7

	summaryOfWork = "## Goal\nDo all pieces that next.sh names.\n## State\nsh next.sh says which one is next."

	goalMark = "MARK-GOAL-7c1f"
	firstAsk = "MARK-ASK-55d0"
)

// work is what a session has to do. Each piece is a file that has to be changed in two
// lines, and a test of it that fails after the first change.
const (
	nextPiece = `[ -e enough ] && echo ALL DONE && exit 0
left=$(grep -rL "note: mended" work | sort | head -1)
[ -z "$left" ] && echo ALL DONE && exit 0
left=${left#work/}; echo NEXT ${left%.txt}
`
	tryPiece = `grep -q "status: done" work/$1.txt && grep -q "note: mended $1" work/$1.txt && echo PASS $1 || { echo FAIL $1; exit 1; }
`
	checkPieces = `sh next.sh | grep -q "ALL DONE" && exit 0
echo "$(grep -rL "note: mended" work | wc -l) pieces are left"; exit 1
`
)

func pieceText(n int, status, note string) string {
	return fmt.Sprintf("title: piece %d\nstatus: %s\nnote: %s\n", n, status, note) + strings.Repeat("a line that stays as it is\n", n%40)
}

func pieceName(n int) string { return fmt.Sprintf("%05d", n) }

// standIn plays the model. What it says follows from the last messages alone.
type standIn struct {
	t      *testing.T
	mu     sync.Mutex
	scenes map[string]*scene // by the id of the session
	apart  int               // summaries that were asked for outside of a conversation
}

// scene is what the stand-in knows of one session.
type scene struct {
	id       string
	requests int
	fault    string   // what the next requests meet
	times    int      // and how many
	due      int      // the request at which the next one begins
	deck     []string // those that come before all are mixed again
	luck     *rand.Rand
	happens  chan string // what the test has to do to the process
	users    []string    // the messages of the user in the last request
	wrong    []string
	sent     []string // the marks of what the user wrote
	met      []string // what went wrong, with the number of the request
	summed   int
}

// Each comes once before any comes again. Those without a number are done to the process.
var enduranceFaults = map[string]int{
	"429": 2, "429 with a time": 1, "500": 2, "529": 2, "gone": 2, "cut in the text": 1, "cut in the call": 1, "key": 1, "no key": 2,
	"kill": 0, "freeze": 0, "message": 0,
}

func (s *scene) next() {
	if len(s.deck) == 0 {
		for name := range enduranceFaults {
			s.deck = append(s.deck, name)
		}
		slices.Sort(s.deck)
		s.luck.Shuffle(len(s.deck), func(i, j int) { s.deck[i], s.deck[j] = s.deck[j], s.deck[i] })
	}
	name := s.deck[0]
	s.deck = s.deck[1:]
	s.due = s.requests + 3 + s.luck.IntN(4)
	s.met = append(s.met, fmt.Sprintf("%d %s", s.requests, name))
	if n := enduranceFaults[name]; n > 0 {
		s.fault, s.times = name, n
		return
	}
	select {
	case s.happens <- name:
	default: // the test is behind with what it has to do
	}
}

type chatMessage struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	ToolCalls []struct {
		Function struct{ Name, Arguments string } `json:"function"`
	} `json:"tool_calls"`
}

type standInCall struct {
	name string
	args map[string]any
}

var (
	sessionOfPrompt = regexp.MustCompile(`worktrees/session-([0-9a-z]+)`)
	pieceOfCall     = regexp.MustCompile(`(?:work/|try\.sh )(\d{5})`)
	nextOfResult    = regexp.MustCompile(`NEXT (\d{5})`)
	noteMark        = regexp.MustCompile(`NOTE-\d+:`)
)

func (m *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []chatMessage `json:"messages"`
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil || json.Unmarshal(raw, &body) != nil || len(body.Messages) == 0 {
		http.NotFound(w, r)
		return
	}
	found := sessionOfPrompt.FindStringSubmatch(body.Messages[0].Content)
	if strings.HasPrefix(body.Messages[0].Content, "You create a dense") { // a summary from a transcript, when the conversation leaves no room for it
		m.mu.Lock()
		m.apart++
		m.mu.Unlock()
		sendFrames(w, standInFrames(summaryOfWork, nil, len(raw)/4))
		return
	}
	if found == nil {
		m.t.Errorf("a request of no session: %.300s", body.Messages[0].Content)
		http.NotFound(w, r)
		return
	}
	s, fault := m.asked(found[1], body.Messages)
	if fault == "key" && strings.HasPrefix(r.URL.Path, "/spare/") { // it is about that of the main model
		fault = ""
	}
	if refused(w, fault) {
		return
	}
	text, calls := s.answer(body.Messages)
	if len(calls) > 0 { // what only a summary takes away again
		text = strings.Repeat("It says at length what it thinks of this step. ", 25)
	}
	frames := standInFrames(text, calls, len(raw)/4)
	switch fault {
	case "cut in the text":
		frames = standInFrames("I look at", nil, 0)[:1]
	case "cut in the call":
		if len(calls) > 0 {
			frames = frames[:len(frames)-4]
		}
	}
	sendFrames(w, frames)
	if strings.HasPrefix(fault, "cut") {
		hangUp(w)
	}
}

func sendFrames(w http.ResponseWriter, frames []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, frame := range frames {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
	}
}

// refused answers with a fault that comes instead of an answer, and reports whether it did.
func refused(w http.ResponseWriter, fault string) bool {
	status, said := 0, "not now"
	switch fault {
	case "429 with a time":
		w.Header().Set("Retry-After", "1")
		status = http.StatusTooManyRequests
	case "429", "500", "529":
		status, _ = strconv.Atoi(fault)
	case "key", "no key":
		status, said = http.StatusUnauthorized, "Invalid API key"
	case "gone":
		hangUp(w)
		return true
	default:
		return false
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, said)
	return true
}

// hangUp ends the connection as a network does that is gone.
func hangUp(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok && w.Header().Get("Content-Type") != "" {
		f.Flush()
	}
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// asked notes a request of session id, looks whether all is there that has to be, and says
// what goes wrong with it.
func (m *standIn) asked(id string, msgs []chatMessage) (s *scene, fault string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s = m.scenes[id]; s == nil {
		s = &scene{id: id, luck: rand.New(rand.NewPCG(enduranceSeed, uint64(len(m.scenes)))), happens: make(chan string, 64), due: 4}
		m.scenes[id] = s
	}
	s.requests++
	s.users = s.users[:0]
	for _, msg := range msgs {
		if msg.Role == string(llm.RoleUser) {
			s.users = append(s.users, msg.Content)
		}
	}
	all := strings.Join(s.users, "\n")
	if n := strings.Count(all, goalMark) + strings.Count(all, firstAsk); n == 0 {
		s.wrong = append(s.wrong, fmt.Sprintf("request %d does not have what was asked for first", s.requests))
	}
	said := noteMark.FindAllString(all, -1)
	slices.Sort(said)
	if once := slices.Compact(slices.Clone(said)); len(once) != len(said) {
		s.wrong = append(s.wrong, fmt.Sprintf("request %d has a message of the user twice: %q", s.requests, said))
	}
	if strings.Contains(msgs[len(msgs)-1].Content, "about to be replaced by a summary") {
		s.summed++
	}
	if s.times == 0 && s.requests >= s.due {
		s.next()
	}
	if s.times > 0 {
		s.times--
		return s, s.fault
	}
	return s, ""
}

// answer is what the model says next, and which tools it calls.
func (s *scene) answer(msgs []chatMessage) (text string, calls []standInCall) {
	last := msgs[len(msgs)-1]
	shell := func(command string) standInCall { return standInCall{"bash", map[string]any{"command": command}} }
	piece := ""
	for i := len(msgs) - 1; i >= 0 && piece == ""; i-- {
		for _, c := range msgs[i].ToolCalls {
			if n := pieceOfCall.FindStringSubmatch(c.Function.Arguments); n != nil {
				piece = n[1]
			}
		}
	}
	file := "work/" + piece + ".txt"
	edit := func(before, after string) []standInCall {
		return []standInCall{{"edit_file", map[string]any{"path": file, "old_text": before, "new_text": after}}}
	}
	chance := func(what string) float64 { // the same for the same piece, whenever it is asked
		h := fnv.New64a()
		_, _ = h.Write([]byte(what + piece))
		return rand.New(rand.NewPCG(enduranceSeed, h.Sum64())).Float64()
	}
	if strings.Contains(last.Content, "about to be replaced by a summary") {
		return summaryOfWork, nil
	}
	if last.Role != string(llm.RoleTool) {
		return "", []standInCall{shell("sh next.sh")}
	}
	switch next := nextOfResult.FindStringSubmatch(last.Content); {
	case strings.Contains(last.Content, "ALL DONE"):
		return "All pieces of the work are done.", nil
	case strings.Contains(last.Content, "PASS ") && chance("rest") < .25:
		return "Piece " + piece + " is done.", nil // and the turn
	case next != nil:
		piece = next[1]
		calls = []standInCall{{"read_file", map[string]any{"path": "work/" + piece + ".txt"}}}
		if chance("read") < .5 { // something long beside it
			calls = slices.Insert(calls, 0, standInCall{"read_file", map[string]any{"path": "long.txt"}})
		}
		return "", calls
	case piece == "":
		return "", []standInCall{shell("sh next.sh")}
	case strings.Contains(last.Content, "FAIL "):
		return "", edit("note: none", "note: mended "+piece)
	case strings.Contains(last.Content, "status: open"):
		return "", edit("status: open", "status: done")
	}
	return "", []standInCall{shell("sh try.sh " + piece + " && sh next.sh")} // one command, as each starts a process that is slow with -race
}

func standInFrames(text string, calls []standInCall, tokens int) (frames []string) {
	frame := func(v map[string]any) {
		raw, _ := json.Marshal(v)
		frames = append(frames, string(raw))
	}
	delta := func(d map[string]any) { frame(map[string]any{"choices": []any{map[string]any{"delta": d}}}) }
	if text != "" {
		delta(map[string]any{"content": text})
	}
	for i, c := range calls {
		raw, _ := json.Marshal(c.args)
		id := strconv.FormatUint(rand.Uint64(), 36)
		for part, half := range []string{string(raw[:len(raw)/2]), string(raw[len(raw)/2:])} {
			call := map[string]any{"index": i, "function": map[string]any{"arguments": half}}
			if part == 0 {
				call["id"], call["type"], call["function"] = id, "function", map[string]any{"name": c.name, "arguments": half}
			}
			delta(map[string]any{"tool_calls": []any{call}})
		}
	}
	reason := "stop"
	if len(calls) > 0 {
		reason = "tool_calls"
	}
	frame(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": reason}}})
	frame(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": tokens, "completion_tokens": 20}})
	return append(frames, "[DONE]")
}

// A session of this test notes what its process takes, for as long as it lives.
func init() {
	dir := os.Getenv(enduranceStats)
	if dir == "" || len(os.Args) < 2 || os.Args[1] != sessionCommand {
		return
	}
	go func() {
		defer crash.Recover()
		f, err := os.OpenFile(filepath.Join(dir, os.Args[2]+"-"+strconv.Itoa(os.Getpid())), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		for {
			time.Sleep(300 * time.Millisecond)
			metrics.Read(live)
			files, _ := os.ReadDir("/dev/fd")
			_, _ = fmt.Fprintln(f, runtime.NumGoroutine(), len(files), live[0].Value.Uint64())
		}
	}()
}

// endurance is a run of this test.
type endurance struct {
	*fleetRig
	mind  *standIn
	stats string
	began time.Time
	notes int
}

func TestIntegrationKodeEndures(t *testing.T) {
	length, _ := time.ParseDuration(os.Getenv(enduranceLength))
	pieces, patience := 8, 10*time.Minute // on a busy machine; it takes half a minute
	if length > 0 {
		pieces, patience = max(pieces, int(2*length.Seconds())), length+10*time.Minute
	}
	r := newProcessRig(t, "")
	e := &endurance{fleetRig: r, mind: &standIn{t: t, scenes: map[string]*scene{}}, stats: t.TempDir(), began: time.Now()}
	srv := httptest.NewServer(e.mind)
	t.Cleanup(srv.Close)
	t.Setenv(enduranceStats, e.stats)
	e.prepare(srv.URL, pieces)

	auto := func(d *dispatch) { d.opts.PermissionMode = "auto" }
	goal := e.start(`/goal check="sh check.sh" Do every piece of work that next.sh names. `+goalMark, auto)
	e.wait(goal, "at work", func(fleet.Session) bool { return e.scene(goal) != nil })
	asked := e.start("Do the pieces of work that next.sh names. "+firstAsk, auto)
	e.wait(asked, "at work", func(fleet.Session) bool { return e.scene(asked) != nil })

	deadline := time.Now().Add(patience)
	for ids := []string{goal, asked}; len(ids) > 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			for _, id := range ids {
				t.Errorf("%s is not done: %s", id, e.standing(id))
			}
			break
		}
		ids = slices.DeleteFunc(ids, func(id string) bool {
			if length > 0 && time.Since(e.began) > length {
				e.enough(id)
			}
			return e.tend(id, id == goal)
		})
	}
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left, _ := filepath.Glob(filepath.Join(r.home, "projects", "*", "goal-*.json"))
		if len(left) == 0 {
			break
		}
		if time.Now().After(until) {
			t.Errorf("the goal is not reached: %s", e.standing(goal))
			break
		}
	}
	for _, id := range []string{goal, asked} {
		t.Logf("%s after %s: %s", id, time.Since(e.began).Round(time.Second), e.standing(id))
		e.judge(id, pieces, length > 0)
	}
	e.mind.mu.Lock()
	summed := e.mind.apart
	for _, s := range e.mind.scenes {
		summed += s.summed
	}
	e.mind.mu.Unlock()
	if summed == 0 {
		t.Error("nothing was ever summarized, so this shows less than it should")
	}
	t.Logf("%d summaries, and kode keeps %s", summed, e.disk())
}

// disk is what lies in the home of kode, in KB and without what is small.
func (e *endurance) disk() string {
	sizes := map[string]int64{}
	_ = filepath.WalkDir(e.home, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() { // kode may just have removed it
			parts := strings.Split(strings.TrimPrefix(path, e.home+"/"), "/")
			if parts[0] == "projects" && len(parts) > 2 {
				parts = parts[2:]
			}
			if info, err := d.Info(); err == nil {
				sizes[parts[0]] += info.Size() >> 10
			}
		}
		return nil
	})
	maps.DeleteFunc(sizes, func(_ string, size int64) bool { return size < 100 })
	return fmt.Sprint(sizes)
}

// prepare puts the work into the repository, and a model with a small window into the settings.
func (e *endurance) prepare(url string, pieces int) {
	e.t.Helper()
	files := map[string]string{
		filepath.Join(e.repo, "next.sh"): nextPiece, filepath.Join(e.repo, "try.sh"): tryPiece, filepath.Join(e.repo, "check.sh"): checkPieces,
		filepath.Join(e.repo, "long.txt"): strings.Repeat("one line of a long text that fills the window\n", 150),
		filepath.Join(e.home, "config.yaml"): fmt.Sprintf(`providers:
  default: {base_url: "%[1]s/main", api_key_env: KODE_API_KEY}
  other: {base_url: "%[1]s/spare", api_key_env: KODE_API_KEY}
models:
  main: {model: m, context_window: %[2]d, fallbacks: [spare]}
  choices:
    - {provider: other, model: spare, context_window: %[2]d}
permissions:
  allow_commands: ["sh next.sh", "sh try.sh", "sh check.sh"]
ui: {prompt_suggestions: "off"}
`, url, 18000),
	}
	for n := 1; n <= pieces; n++ {
		files[filepath.Join(e.repo, "work", pieceName(n)+".txt")] = pieceText(n, "open", "none")
	}
	if err := os.MkdirAll(filepath.Join(e.repo, "work"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	for path, text := range files {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
	e.git("add", "-A")
	e.git("commit", "-qm", "the work")
}

func (e *endurance) scene(id string) *scene {
	e.mind.mu.Lock()
	defer e.mind.mu.Unlock()
	return e.mind.scenes[id]
}

// say has the user write to a session, as somebody does who comes back to it.
func (e *endurance) say(id, text string) {
	e.t.Helper()
	e.notes++
	mark := fmt.Sprintf("NOTE-%d:", e.notes)
	e.mind.mu.Lock()
	s := e.mind.scenes[id]
	s.sent = append(s.sent, mark)
	e.mind.mu.Unlock()
	e.send(id, mark+" "+text)
}

// enough ends the work of a session at the time that was given.
func (e *endurance) enough(id string) {
	if err := os.WriteFile(filepath.Join(e.row(id).Worktree, "enough"), nil, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// tend does to a session what comes next, and reports whether it is done.
func (e *endurance) tend(id string, goal bool) (done bool) {
	s := e.scene(id)
	select {
	case what := <-s.happens:
		e.happens(id, what, goal)
		return false
	default:
	}
	row := e.row(id)
	switch {
	case strings.HasPrefix(row.Summary, "goes on at ") && !row.InTurn: // after an error, in a quarter of an hour
		e.say(id, "the key is right again, go on")
		e.wait(id, "at work again", func(row fleet.Session) bool { return row.InTurn || !strings.HasPrefix(row.Summary, "goes on at ") })
	case row.State != fleet.Completed || row.InTurn:
	case e.left(row) > 0 && !goal:
		e.say(id, "do the next pieces")
		e.wait(id, "at work again", func(row fleet.Session) bool { return row.InTurn || row.State != fleet.Completed })
	default:
		e.mind.mu.Lock()
		defer e.mind.mu.Unlock()
		return e.left(row) == 0 && len(s.happens) == 0 && e.arrived(s)
	}
	return false
}

// arrived reports whether the last request has the last message of the user. The caller holds
// the lock of the model.
func (e *endurance) arrived(s *scene) bool {
	return len(s.sent) == 0 || strings.Contains(strings.Join(s.users, "\n"), s.sent[len(s.sent)-1])
}

func (e *endurance) happens(id, what string, goal bool) {
	e.t.Helper()
	row := e.row(id)
	switch what {
	case "message":
		e.say(id, "how far are you?")
	case "freeze":
		if isUp(row) && syscall.Kill(row.PID, syscall.SIGSTOP) == nil {
			time.Sleep(time.Second)
			_ = syscall.Kill(row.PID, syscall.SIGCONT)
		}
	case "kill":
		if !isUp(row) {
			return
		}
		_ = syscall.Kill(row.PID, syscall.SIGKILL)
		e.wait(id, "dead", func(row fleet.Session) bool { return !row.Alive })
		if err := e.s.respawn(e.t.Context(), e.row(id)); err != nil {
			e.t.Error(err)
		}
		if goal {
			e.send(id, "/goal resume")
		}
	}
}

// left counts the pieces that a session has not done.
func (e *endurance) left(row fleet.Session) (n int) {
	if _, err := os.Stat(filepath.Join(row.Worktree, "enough")); err == nil {
		return 0
	}
	files, _ := filepath.Glob(filepath.Join(row.Worktree, "work", "*.txt"))
	for _, file := range files {
		if raw, _ := os.ReadFile(file); !strings.Contains(string(raw), "note: mended") {
			n++
		}
	}
	return n
}

func (e *endurance) standing(id string) string {
	row, s := e.row(id), e.scene(id)
	e.mind.mu.Lock()
	defer e.mind.mu.Unlock()
	return fmt.Sprintf("%s, in a turn %v, alive %v: %q; %d pieces are left after %d requests with %d summaries and %d messages of the user; it met %q",
		row.State, row.InTurn, row.Alive, row.Summary, e.left(row), s.requests, s.summed, len(s.sent), s.met[max(0, len(s.met)-20):])
}

// judge looks at what a session has done.
func (e *endurance) judge(id string, pieces int, cut bool) {
	e.t.Helper()
	row, s := e.row(id), e.scene(id)
	for n := 1; n <= pieces; n++ {
		raw, err := os.ReadFile(filepath.Join(row.Worktree, "work", pieceName(n)+".txt"))
		switch string(raw) {
		case pieceText(n, "done", "mended "+pieceName(n)):
			continue
		case pieceText(n, "open", "none"), pieceText(n, "done", "none"):
			if cut { // the time was over
				continue
			}
		}
		e.t.Errorf("%s: piece %d is not done exactly once, %v:\n%.200s", id, n, err, raw)
	}
	for line := range strings.Lines(e.gitIn(row.Worktree, "status", "--porcelain")) {
		if !strings.Contains(line, " work/") && !strings.HasSuffix(strings.TrimSpace(line), " enough") {
			e.t.Errorf("%s changed something else: %s", id, line)
		}
	}
	e.mind.mu.Lock()
	defer e.mind.mu.Unlock()
	if len(s.wrong) > 0 {
		e.t.Errorf("%s: %d faults, the first is: %s", id, len(s.wrong), s.wrong[0])
	}
	// A summary keeps what the user wrote first and last, and not all of a night. In this
	// small window it has room for a few of the openings that /goal resume sends, and for these.
	all, sent := strings.Join(s.users, "\n"), s.sent[max(0, len(s.sent)-8):]
	for _, mark := range sent {
		if n := strings.Count(all, mark); n != 1 {
			e.t.Errorf("%s: the last request has %s %d times. The user has written:\n%.6000s", id, mark, n, all)
		}
	}
	e.steady(id, cut)
}

// steady compares the first third of the longest life of a process of the session with the last. long
// says that the run was to last: a short one may be over before there is enough to compare.
func (e *endurance) steady(id string, long bool) {
	e.t.Helper()
	files, _ := filepath.Glob(filepath.Join(e.stats, id+"-*"))
	var rows [][3]float64
	for _, file := range files {
		raw, _ := os.ReadFile(file)
		var life [][3]float64
		for line := range strings.Lines(string(raw)) {
			var v [3]float64
			if n, _ := fmt.Sscan(line, &v[0], &v[1], &v[2]); n == 3 {
				life = append(life, v)
			}
		}
		if len(life) > len(rows) {
			rows = life
		}
	}
	if len(rows) < 30 {
		say := e.t.Logf
		if long {
			say = e.t.Errorf
		}
		say("%s: no process of it lived long enough to say what it takes: %d notes in %d files", id, len(rows), len(files))
		return
	}
	middle := func(part [][3]float64, of int) float64 {
		var v []float64
		for _, row := range part {
			v = append(v, row[of])
		}
		slices.Sort(v)
		return v[len(v)/2]
	}
	for i, what := range []struct {
		name      string
		more, and float64 // how much more the last third may have: so many times, and so much
	}{{"goroutines", 1.2, 10}, {"open files", 1.2, 10}, {"bytes in use", 1.5, 16 << 20}} {
		first, last := middle(rows[:len(rows)/3], i), middle(rows[len(rows)-len(rows)/3:], i)
		e.t.Logf("%s: %s %.0f and then %.0f", id, what.name, first, last)
		if last > first*what.more+what.and {
			e.t.Errorf("%s: %s grew from %.0f to %.0f", id, what.name, first, last)
		}
	}
}
