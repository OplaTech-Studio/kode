package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fakeSessions has the sessions "a" and "b", whose conversations the test writes.
type fakeSessions struct {
	mu       sync.Mutex
	rows     []Row
	feeds    map[string]*fleet.Feed
	sent     []string
	asks     string // the id of the question that is open
	question ui.PageQuestion
	recap    Recap
	busy     bool // it takes no answer
	follows  int
	looks    int // at the list
}

func newFakeSessions() *fakeSessions {
	return &fakeSessions{rows: []Row{{ID: "a", Title: "First", State: RowWorks}, {ID: "b", Title: "Second", State: RowDone}}, feeds: map[string]*fleet.Feed{"a": fleet.NewFeed(), "b": fleet.NewFeed()}}
}

func (f *fakeSessions) List(context.Context) ([]Row, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.looks++
	return slices.Clone(f.rows), nil
}

func (f *fakeSessions) Folders(context.Context) ([]Folder, error) {
	return []Folder{{Path: "/x/notes", Name: "notes"}}, nil
}

func (f *fakeSessions) Follow(ctx context.Context, id string, feed *fleet.Feed) {
	f.mu.Lock()
	f.follows++
	from := f.feeds[id]
	f.mu.Unlock()
	if from == nil {
		return
	}
	for pos := uint64(0); ctx.Err() == nil; {
		changes, now := from.Since(pos)
		for _, c := range changes {
			feed.Apply(c)
		}
		pos = now
		_ = from.Wait(ctx, pos)
	}
}

func (f *fakeSessions) Send(_ context.Context, id string, m Message) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.feeds[id] == nil {
		return "", fleet.ErrNotFound
	}
	if m.Text == "refuse" {
		return "", RefusedError{Why: "Not now."}
	}
	if m.Text == "ask" && m.Agreed != "The title" {
		return "", ConfirmError{Title: "The title", Asks: "Sure?", Notes: []string{"Because."}}
	}
	line := id + ": " + m.Text
	if len(m.Images) > 0 {
		line += fmt.Sprintf(" [%d images]", len(m.Images))
	}
	f.sent = append(f.sent, line)
	return id, nil
}

func (f *fakeSessions) Stop(context.Context, string) error { return nil }

func (f *fakeSessions) Start(_ context.Context, folder string, m Message) (string, error) {
	if folder != "/x/notes" {
		return "", RefusedError{Why: "A session begins in a folder where kode was before."}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	line := "new: " + m.Text
	if len(m.Images) > 0 {
		line += fmt.Sprintf(" [%d images]", len(m.Images))
	}
	f.sent = append(f.sent, line)
	return "c", nil
}

func (f *fakeSessions) Answer(ctx context.Context, id, question string, a ui.OutsideAnswer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy && a.Option == 0 {
		f.mu.Unlock()
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		f.mu.Lock()
		f.sent = append(f.sent, "taken back")
		return ctx.Err()
	}
	if question == "" || question != f.asks {
		return fleet.ErrAnswered
	}
	f.asks = ""
	f.sent = append(f.sent, fmt.Sprint(id, " answers ", a.Option, " ", a.Digest, " ", a.Note))
	return nil
}

func (f *fakeSessions) Question(_ context.Context, id string) (ui.PageQuestion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.feeds[id] == nil {
		return ui.PageQuestion{}, fleet.ErrNotFound
	}
	if f.asks == "" || f.question.ID != f.asks {
		return ui.PageQuestion{}, fleet.ErrAnswered
	}
	return f.question, nil
}

func (f *fakeSessions) Recap(_ context.Context, id string, all bool) (Recap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.feeds[id] == nil {
		return Recap{}, fleet.ErrNotFound
	}
	out := f.recap
	if out.Since == "" {
		out.Since = "Since you wrote \"hi\", 10m ago"
	}
	out.All = all
	return out, nil
}

func (f *fakeSessions) Changes(_ context.Context, id string) (Changes, error) {
	return Changes{Summary: "1 file in " + id, Files: []ui.PageBlock{}}, nil
}

func (f *fakeSessions) Rename(context.Context, string, string) error   { return nil }
func (f *fakeSessions) SetModel(context.Context, string, string) error { return nil }
func (f *fakeSessions) Offers(context.Context, string, string) (Offers, error) {
	return Offers{Commands: []Offer{{Name: "weekly", Does: "the report of the week"}, {Name: "goal", Takes: "<what has to be true>"}}}, nil
}
func (f *fakeSessions) SetMode(context.Context, string, string) error { return nil }
func (f *fakeSessions) End(context.Context, string) error             { return nil }

// pageCopy is what a page has made of the events that it heard.
type pageCopy struct {
	id      string
	entries []setEntry
	status  string
	list    string
}

func (p *pageCopy) hear(t *testing.T, kind, id, data string) {
	t.Helper()
	switch kind {
	case "list":
		p.list = data
	case "talk":
		var e talkEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		if e.Cut != nil && *e.Cut < len(p.entries) {
			p.entries = p.entries[:*e.Cut]
		}
		for _, s := range e.Set {
			if s.At > len(p.entries) {
				t.Fatalf("entry %d comes before %d", s.At, len(p.entries))
			}
			if s.At == len(p.entries) {
				p.entries = append(p.entries, setEntry{})
			}
			s.Blocks = append(slices.Clone(p.entries[s.At].Blocks[:s.From]), s.Blocks...)
			s.From = 0
			p.entries[s.At] = s
		}
		if e.Status != nil {
			p.status = string(e.Status)
		}
		if id != "" {
			p.id = id
		}
	}
}

// listen hears events until enough says so. With most the connection breaks after so many lines,
// or once nothing more comes.
func (p *pageCopy) listen(t *testing.T, address string, v visitor, most int, enough func() bool) {
	t.Helper()
	patience := 20 * time.Second
	if most > 0 {
		patience = 150 * time.Millisecond
	}
	ctx, end := context.WithTimeout(t.Context(), patience)
	defer end()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/api/events?session=a", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(v.Cookie)
	req.Header.Set("Kode-Page", v.kept)
	req.Header.Set("Last-Event-ID", p.id)
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil && most > 0 {
		return // on a busy machine it broke before it was there
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	in := bufio.NewReader(res.Body)
	kind, id := "", ""
	for n := 0; most == 0 || n < most; n++ {
		line, err := in.ReadString('\n')
		if err != nil && most > 0 {
			return
		}
		if err != nil {
			t.Fatalf("the stream ends: %v; the page has %+v", err, p.entries)
		}
		name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), ": ")
		switch name {
		case "id":
			id = value
		case "event":
			kind = value
		case "data":
			p.hear(t, kind, id, value)
			id = ""
		}
		if enough != nil && enough() {
			return
		}
	}
}

// has reports whether the page shows what the feed holds.
func (p *pageCopy) has(want []fleet.Entry) bool {
	if len(p.entries) != len(want) {
		return false
	}
	for i, e := range want {
		got := p.entries[i]
		if got.Kind != e.Kind || got.State != e.State || e.Kind != fleet.EntryText && got.Text != e.Text {
			return false
		}
		if e.Kind == fleet.EntryText {
			if raw, _ := json.Marshal(got.Blocks); string(raw) != wantBlocks(e.Text, i == len(want)-1) {
				return false
			}
		}
	}
	return true
}

func wantBlocks(text string, more bool) string {
	t := talk{marks: ui.NewPages(), made: map[int]madeText{}}
	raw, _ := json.Marshal(t.blocks(0, text, more))
	return string(raw)
}

// The connection breaks after every line that the server may have sent, while the conversation
// goes on, and in the end the page has all of it, each thing once.
func TestNothingIsLostOrDoubleWhenTheConnectionBreaks(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	address := r.serve(t)
	phone := r.signIn(t, local, "iPhone")
	feed := r.sessions.feeds["a"]
	var now []fleet.Entry
	p := &pageCopy{}
	for round := range 60 {
		switch round % 6 {
		case 0:
			now = append(now, fleet.Entry{Kind: fleet.EntryMe, Text: fmt.Sprint("say ", round)})
		case 1:
			now = append(now, fleet.Entry{Kind: fleet.EntryStep, What: "Read", How: "a.go", State: fleet.StepRuns})
		case 2:
			now[len(now)-1].State = ""
		case 3:
			now = append(now, fleet.Entry{Kind: fleet.EntryText, Text: "# One\n\ntwo"})
		case 4:
			now[len(now)-1].Text += "\n\n- three\n- four"
		case 5:
			if round%12 == 5 {
				now = now[:len(now)-2] // the user goes back
			}
		}
		feed.Sync(now)
		feed.SetStatus(map[string]int{"round": round})
		p.listen(t, address, phone, 1+round%17, nil)
	}
	p.listen(t, address, phone, 0, func() bool { return p.has(now) && p.status == `{"round":59}` })

	other := &pageCopy{} // a device that comes only now
	other.listen(t, address, phone, 0, func() bool { return other.has(now) && other.list != "" })
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if r.sessions.follows != 1 {
		t.Errorf("the session is followed %d times", r.sessions.follows)
	}
}

// Of a text that grows only the blocks that change are sent.
func TestOnlyTheEndOfATextIsSentAgain(t *testing.T) {
	t.Parallel()
	feed := fleet.NewFeed()
	v := &showing{t: &talk{id: "a", name: "n", feed: feed, marks: ui.NewPages(), made: map[int]madeText{}}}
	text := "one\n\n" + strings.Repeat("long ", 1000) + "\n\nlast"
	feed.Sync([]fleet.Entry{{Kind: fleet.EntryText, Text: text}})
	if first, _ := v.next(); len(first) != 1 || len(first[0].body) < 5000 || first[0].id == "" {
		t.Fatalf("at first: %d events", len(first))
	}
	feed.Sync([]fleet.Entry{{Kind: fleet.EntryText, Text: text + " words"}})
	then, _ := v.next()
	if len(then) != 1 || len(then[0].body) > 200 || !strings.Contains(string(then[0].body), `"from":2`) || !strings.Contains(string(then[0].body), "last words") {
		t.Errorf("then: %d events, %.300s", len(then), then[0].body)
	}
	if again, _ := v.next(); again != nil {
		t.Errorf("nothing new is %d events", len(again))
	}
}

// A message that the page sends twice, as it has heard no answer, arrives once.
func TestAMessageArrivesOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	phone := r.signIn(t, local, "iPhone")
	send := func(key, text string) int {
		return r.call("POST", local, "/api/send", fmt.Sprintf(`{"session":"a","key":%q,"text":%q}`, key, text), with(phone)).Code
	}
	const one, two = "0123456789abcdef", "0123456789abcdeX"
	answers := make(chan int, 20)
	for range 20 {
		go func() { answers <- send(one, "push it") }()
	}
	for range 20 {
		if code := <-answers; code != 200 {
			t.Errorf("answer %d", code)
		}
	}
	if code := send(two, "refuse"); code != 409 {
		t.Errorf("a refusal: %d", code)
	}
	w := r.call("POST", local, "/api/send", `{"session":"a","key":"0123456789abcdeY","text":"ask"}`, with(phone))
	if w.Code != 409 || strings.TrimSpace(w.Body.String()) != `{"code":"confirm","text":"Sure?","title":"The title","asks":"Sure?","notes":["Because."]}` {
		t.Errorf("a question: %d %s", w.Code, w.Body)
	}
	if w := r.call("POST", local, "/api/send", `{"session":"a","key":"0123456789abcdeY","text":"ask","agreed":"The title"}`, with(phone)); w.Code != 200 {
		t.Errorf("after a yes: %d %s", w.Code, w.Body)
	}
	if code := send(two, "push it"); code != 200 { // the first try has not gone out
		t.Errorf("after a refusal: %d", code)
	}
	if want := []string{"a: push it", "a: ask", "a: push it"}; !slices.Equal(r.sessions.sent, want) {
		t.Errorf("sent: %q", r.sessions.sent)
	}
}

// A message that failed first and was sent again counts once for as long as any other.
func TestAMessageThatFailedFirstArrivesOnce(t *testing.T) {
	t.Parallel()
	var s sent
	done := 0
	send := func(key string, err error) {
		_, _ = s.once(t.Context(), key, func() (string, error) { done++; return "", err })
	}
	send("it", errors.New("the computer sleeps"))
	send("it", nil)
	for i := range keptKeys - 1 {
		send(fmt.Sprint(i), nil)
	}
	before := done
	if send("it", nil); done != before {
		t.Error("the message arrived twice")
	}
}

// A second tap finds the answer given, and another device is told that it came too late.
func TestAnAnswerCountsOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.sessions.asks = "q1"
	first, second := r.signIn(t, local, "phone"), r.signIn(t, local, "tablet")
	body := `{"session":"a","question":"q1","digest":"d","option":1,"note":"later"}`
	for i, tc := range []struct {
		from visitor
		body string
		want int
	}{{first, body, 200}, {first, body, 200}, {second, body, 409}, {second, strings.Replace(body, "q1", "", 1), 409}, {second, `{"session":"a","option":"1"}`, 400}} {
		w := r.call("POST", local, "/api/answer", tc.body, with(tc.from))
		if w.Code != tc.want || w.Code == 409 && !strings.Contains(w.Body.String(), `"answered"`) {
			t.Errorf("answer %d: %d %s, want %d", i, w.Code, w.Body, tc.want)
		}
	}
	if got := strings.Join(r.sessions.sent, "|"); got != "a answers 1 d later" {
		t.Errorf("the session got %q", got)
	}
}

func (r *rig) serves() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.life != nil
}

// A session that is busy does not take the Yes of a page. The page may go away, and the No of the
// user is another answer, which does not hear what becomes of the Yes. The end of kode web waits
// until the Yes is taken back.
func TestAnAnswerOnItsWay(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.sessions.asks, r.sessions.busy = "q1", true
	phone := r.signIn(t, local, "phone")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- r.Serve(ctx, l) }()
	for !r.serves() { // no page is answered before that
		time.Sleep(time.Millisecond)
	}
	yes := make(chan int, 1)
	page, leave := context.WithCancel(t.Context())
	go func() {
		yes <- r.call("POST", local, "/api/answer", `{"session":"a","question":"q1","option":0}`, with(phone), func(r *http.Request) { *r = *r.WithContext(page) }).Code
	}()
	for r.answers.TryLock() { // it is not on its way yet
		r.answers.Unlock()
		time.Sleep(time.Millisecond)
	}
	leave()
	if w := r.call("POST", local, "/api/answer", `{"session":"a","question":"q1","option":2}`, with(phone)); w.Code != http.StatusOK {
		t.Errorf("the No: %d %s", w.Code, w.Body)
	}
	select {
	case code := <-yes:
		t.Errorf("the Yes went with its page: %d", code)
	case <-time.After(50 * time.Millisecond):
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if got := strings.Join(r.sessions.sent, "|"); got != "a answers 2  |taken back" {
		t.Errorf("at the end the session has got %q", got)
	}
}

// The sessions are looked at often while somebody sees them, seldom for a page that is hidden,
// and not at all for nobody.
func TestHowOftenTheListIsRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.watchList(ctx)
		looks := func() int {
			r.sessions.mu.Lock()
			before := r.sessions.looks
			r.sessions.mu.Unlock()
			time.Sleep(10 * listRarely * listEvery)
			r.sessions.mu.Lock()
			defer r.sessions.mu.Unlock()
			return r.sessions.looks - before
		}
		time.Sleep(listEvery / 2)
		if got := looks(); got != 0 {
			t.Errorf("for nobody: %d", got)
		}
		hidden := &stream{out: make(chan event, 9), end: stop}
		seen := &stream{out: make(chan event, 9), end: stop, front: true}
		r.enter(hidden)
		if got := looks(); got != 10 {
			t.Errorf("for a page that is hidden: %d", got)
		}
		r.enter(seen)
		if got := looks(); got != 10*listRarely {
			t.Errorf("for one that is seen: %d", got)
		}
		r.leave(seen)
		r.leave(hidden)
		if got := looks(); got != 0 {
			t.Errorf("when all are gone: %d", got)
		}
	})
}

func TestALongConversation(t *testing.T) {
	t.Parallel()
	feed := fleet.NewFeed()
	var all []fleet.Entry
	for i := range 2000 {
		all = append(all, fleet.Entry{Kind: fleet.EntryStep, What: "Read", How: fmt.Sprint(i, ".go")}, fleet.Entry{Kind: fleet.EntryText, Text: "Looking at **" + fmt.Sprint(i) + "**."})
	}
	feed.Sync(all)
	v := &showing{t: &talk{id: "a", name: "n", feed: feed, marks: ui.NewPages(), made: map[int]madeText{}}}
	began := time.Now()
	events, _ := v.next()
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("it takes %v", took)
	}
	if len(events) != 10 || events[0].id != "" || events[9].id == "" {
		t.Fatalf("%d events", len(events))
	}
	p := &pageCopy{}
	for _, e := range events {
		p.hear(t, e.kind, e.id, string(e.body))
	}
	if !p.has(all) {
		t.Errorf("the page has %d entries", len(p.entries))
	}
}

// What a command says in Markdown arrives as blocks, as an answer does, and any other as its rows.
func TestACommandThatSpeaksMarkdown(t *testing.T) {
	t.Parallel()
	feed := fleet.NewFeed()
	feed.Sync([]fleet.Entry{{Kind: fleet.EntryShown, What: "/goal", Text: "- **Now:** work", State: fleet.ShownMarkdown}, {Kind: fleet.EntryShown, What: "/cost", Text: "a **b**"}})
	v := &showing{t: &talk{id: "a", name: "n", feed: feed, marks: ui.NewPages(), made: map[int]madeText{}}}
	events, _ := v.next()
	p := &pageCopy{}
	for _, e := range events {
		p.hear(t, e.kind, e.id, string(e.body))
	}
	if raw, _ := json.Marshal(p.entries[0].Blocks); string(raw) != wantBlocks("- **Now:** work", false) || p.entries[0].Text != "" {
		t.Errorf("the page has %+v", p.entries[0])
	}
	if rows := p.entries[1]; rows.Text != "a **b**" || len(rows.Blocks) != 0 {
		t.Errorf("the page has %+v", rows)
	}
}

// Who has the board of a team open gets it alone, and then only the parts of it that change. The
// conversation goes without.
func TestTheBoardGoesToWhoShowsIt(t *testing.T) {
	t.Parallel()
	feed := fleet.NewFeed()
	one := &talk{id: "a", name: "n", feed: feed, marks: ui.NewPages(), made: map[int]madeText{}}
	conversation, board := &showing{t: one}, &boardShown{t: one}
	hears := func(next func() ([]event, uint64)) (all string) {
		events, _ := next()
		for _, e := range events {
			all += e.kind + e.id + string(e.body)
		}
		return all
	}
	if got := hears(board.next); got != "" {
		t.Errorf("before anything is known: %s", got)
	}
	for _, tc := range []struct {
		board map[string]any
		want  string
	}{
		{map[string]any{"goal": "fix it", "done": 1, "notice": "waits"}, `board{"session":"a","board":{"done":1,"goal":"fix it","notice":"waits"}}`},
		{map[string]any{"goal": "fix it", "done": 2, "notice": "waits"}, `board{"session":"a","board":{"done":2}}`},
		{map[string]any{"goal": "fix it", "done": 2}, `board{"session":"a","board":{"notice":null}}`},
		{map[string]any{"goal": "fix it", "done": 2}, ""},
	} {
		feed.SetBoard(tc.board)
		feed.Sync([]fleet.Entry{{Kind: fleet.EntryMe, Text: fmt.Sprint("go on ", len(tc.board), tc.board["done"])}})
		if got := hears(board.next); got != tc.want {
			t.Errorf("the board: %s, want %s", got, tc.want)
		}
		if got := hears(conversation.next); strings.Contains(got, "fix it") || tc.want != "" && !strings.Contains(got, "go on") {
			t.Errorf("the conversation: %s", got)
		}
	}
}

// A page that has another session open fetches only the open question, with the same digest, and
// stops getting it as soon as another page answers.
func TestQuestionEndpointServesOnlyWhatIsOpenNow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	phone, tablet := r.signIn(t, local, "iPhone"), r.signIn(t, local, "iPad")
	q := ui.PageQuestion{Title: "Bash", Asks: "Run this command?", Whole: true, Options: []ui.PageOption{{Number: 0, Label: "Yes", Yes: true}, {Number: 1, Label: "No"}}}.Signed()
	q.ID = "q1"
	r.sessions.asks, r.sessions.question = q.ID, q
	r.sessions.rows[0].State, r.sessions.rows[0].AsksID = RowAsks, q.ID

	if w := r.call("GET", local, "/api/question?session=a", "", with(visitor{phone.Cookie, ""})); w.Code != http.StatusUnauthorized {
		t.Errorf("cookie alone over HTTP: %d", w.Code)
	}
	for _, dev := range []visitor{phone, tablet} {
		w := r.call("GET", local, "/api/question?session=a", "", with(dev))
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("while open: %d %q %s", w.Code, w.Header().Get("Cache-Control"), w.Body)
		}
		var got ui.PageQuestion
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.ID != q.ID || got.Digest != q.Digest || !got.Whole {
			t.Errorf("got %+v, %v; want %+v", got, err, q)
		}
	}
	if w := r.call("GET", local, "/api/question?session=zz", "", with(phone)); w.Code != http.StatusNotFound {
		t.Errorf("unknown session: %d %s", w.Code, w.Body)
	}
	if w := r.call("GET", local, "/api/question?session=", "", with(phone)); w.Code != http.StatusNotFound {
		t.Errorf("missing session: %d %s", w.Code, w.Body)
	}
	if w := r.call("POST", local, "/api/answer", fmt.Sprintf(`{"session":"a","question":%q,"digest":%q,"option":0}`, q.ID, q.Digest), with(phone)); w.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", w.Code, w.Body)
	}
	if w := r.call("GET", local, "/api/question?session=a", "", with(tablet)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"answered"`) {
		t.Errorf("after the other page answered: %d %s", w.Code, w.Body)
	}
}

func TestRecapEndpoint(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	phone := r.signIn(t, local, "iPhone")
	r.sessions.recap = Recap{
		Since:  "Since you wrote \"fix cart\", 2h ago",
		Folder: "shop",
		Copy:   &RecapCopy{Files: []RecapFile{{Path: "cart.py", Added: 18, Deleted: 4}}},
		Done:   []string{"1 file edited: cart.py +18 -4"},
	}
	if w := r.call("GET", local, "/api/recap?session=a", "", with(visitor{phone.Cookie, ""})); w.Code != http.StatusUnauthorized {
		t.Errorf("cookie alone over HTTP: %d", w.Code)
	}
	w := r.call("GET", local, "/api/recap?session=a&all=1", "", with(phone))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("recap: %d %q %s", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	var got Recap
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.All || got.Folder != "shop" || got.Copy == nil || len(got.Copy.Files) != 1 || got.Copy.Files[0].Added != 18 {
		t.Errorf("got %+v, %v", got, err)
	}
	if w := r.call("GET", local, "/api/recap?session=zz", "", with(phone)); w.Code != http.StatusNotFound {
		t.Errorf("unknown session: %d %s", w.Code, w.Body)
	}
}

// A full replay (cut: 0) from a fresh feed with no open question emits an explicit empty asks
// object on the last event so a reconnecting page clears any stale question from an earlier feed.
func TestTalkReplayClearsStaleAsks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		entries    int
		asks       any
		wantChunks int
		wantAsks   string
	}{
		{name: "fresh replay without asks", entries: 2, wantChunks: 1, wantAsks: `{}`},
		{name: "chunked replay without asks", entries: entriesAtOnce + 3, wantChunks: 2, wantAsks: `{}`},
		{name: "fresh replay with live question", entries: 1, asks: map[string]string{"id": "q9"}, wantChunks: 1, wantAsks: `{"id":"q9"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			feed := fleet.NewFeed()
			list := make([]fleet.Entry, tc.entries)
			for i := range list {
				list[i] = fleet.Entry{Kind: fleet.EntryMe, Text: fmt.Sprint("m", i)}
			}
			feed.Sync(list)
			feed.SetStatus(map[string]any{"state": "done", "inTurn": false})
			if tc.asks != nil {
				feed.SetAsks(tc.asks)
			}
			view := &showing{t: &talk{id: "a", name: "n", feed: feed, marks: ui.NewPages(), made: map[int]madeText{}}}
			events, _ := view.next()
			if len(events) != tc.wantChunks {
				t.Fatalf("got %d chunks, want %d", len(events), tc.wantChunks)
			}
			var last talkEvent
			if err := json.Unmarshal(events[len(events)-1].body, &last); err != nil {
				t.Fatal(err)
			}
			if string(last.Asks) != tc.wantAsks {
				t.Errorf("last asks = %s, want %s", last.Asks, tc.wantAsks)
			}
			// An incremental update afterwards must not synthesize asks.
			feed.Sync(slices.Concat(list, []fleet.Entry{{Kind: fleet.EntryMe, Text: "next"}}))
			more, _ := view.next()
			if len(more) != 1 {
				t.Fatalf("incremental chunks = %d, want 1", len(more))
			}
			var inc talkEvent
			if err := json.Unmarshal(more[0].body, &inc); err != nil {
				t.Fatal(err)
			}
			if inc.Asks != nil {
				t.Errorf("incremental update synthesized asks = %s", inc.Asks)
			}
		})
	}
}
