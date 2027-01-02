package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// openStores returns n registries of one home directory, each with connections
// of its own as other processes have them.
func openStores(t *testing.T, n int) []*Store {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	out := make([]*Store, n)
	for i := range out {
		out[i] = Open(home)
		t.Cleanup(func() { _ = out[i].Close() })
	}
	return out
}

func addSession(t *testing.T, s *Store, id, name, prompt string) {
	t.Helper()
	err := s.Create(t.Context(), Session{
		ID: id, SessionID: "transcript-" + id, Name: name, Prompt: prompt, State: Queued,
		Mode: "default", Launch: json.RawMessage(`{}`),
	}, &Message{Text: prompt})
	if err != nil {
		t.Fatal(err)
	}
}

func hold(t *testing.T, s *Store, id string) (release func()) {
	t.Helper()
	release, err := s.Hold(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release) // which also keeps the lock from being collected
	return release
}

func takeAll(t *testing.T, s *Store, id string, revision int64) (out []Message) {
	t.Helper()
	for {
		m, ok, err := s.Take(t.Context(), id, "", revision)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return out
		}
		out = append(out, m)
	}
}

func find(t *testing.T, s *Store, selector string) Session {
	t.Helper()
	n, err := s.Find(t.Context(), selector)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestARegistryNobodyUsedIsNotCreated(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	if list, err := s.List(t.Context()); len(list) != 0 || err != nil || !s.Empty() {
		t.Errorf("list %v, err %v, empty %v", list, err, s.Empty())
	}
	if _, err := s.Find(t.Context(), "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestOnlyTheUserReadsTheRegistry(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	s := Open(home)
	defer func() { _ = s.Close() }()
	addSession(t, s, "a1", "one", "do it")
	files, err := filepath.Glob(filepath.Join(home, "fleet.db*"))
	if err != nil || len(files) < 2 {
		t.Fatalf("files %q, %v", files, err)
	}
	for _, path := range files {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, %v", path, info.Mode(), err)
		}
	}
}

func TestOnlyOneProcessHoldsASession(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 8)
	addSession(t, stores[0], "a1", "one", "do it")
	var holders sync.Map
	var tries sync.WaitGroup
	for i, s := range stores {
		tries.Go(func() {
			switch release, err := s.Hold(t.Context(), "a1"); {
			case err == nil:
				holders.Store(i, release)
			case !errors.Is(err, config.ErrLocked):
				t.Errorf("store %d: %v", i, err)
			}
		})
	}
	tries.Wait()
	held := 0
	holders.Range(func(_, release any) bool {
		held++
		if !find(t, stores[0], "a1").Alive {
			t.Error("a held session is shown as not alive")
		}
		release.(func())()
		return true
	})
	if held != 1 {
		t.Errorf("%d processes held the session", held)
	}
	if find(t, stores[0], "a1").Alive {
		t.Error("alive after its process let go")
	}
	hold(t, stores[3], "a1")()
}

// Many views and sessions look at the list at once. None of them may take
// another one that looks for the process of a session, nor keep one from
// starting.
func TestLookingAtASessionIsNoSignOfLife(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 6)
	addSession(t, stores[0], "a1", "one", "do it")
	hold(t, stores[0], "a1")() // so that its directory is there
	look := func(looks int, saw func()) (all *sync.WaitGroup) {
		all = &sync.WaitGroup{}
		for _, s := range stores {
			all.Go(func() {
				for range looks {
					if s.held("a1") {
						saw()
					}
				}
			})
		}
		return all
	}
	var alive atomic.Int32
	look(300, func() { alive.Add(1) }).Wait()
	if n := alive.Load(); n > 0 {
		t.Errorf("a session without a process looked alive %d times", n)
	}
	looking := look(2000, func() {})
	for range 20 {
		hold(t, stores[0], "a1")()
	}
	looking.Wait()
}

func TestADeadProcessDoesNotLeaveAWorkingSession(t *testing.T) {
	t.Parallel()
	question := &Question{ID: "q1", Parts: []QuestionPart{{Text: "Which one?"}}}
	for name, tc := range map[string]struct {
		last Report
		want State
		says string
	}{
		"in a turn":             {Report{State: Working, InTurn: true, Summary: "Editing a.go"}, Stopped, "its process ended in the middle of a turn; it goes on when you open it"},
		"waiting for an answer": {Report{State: NeedsInput, Waiting: WaitQuestion, InTurn: true, Question: question}, Stopped, "its process ended while it waited for you; it goes on when you open it"},
		"in the queue":          {Report{State: Queued, InTurn: true}, Stopped, "its process ended before it could begin; it goes on when you open it"},
		"waiting for its time":  {Report{State: Working, Summary: "looks again at 15:04: the build"}, Stopped, "its process ended; it goes on when you open it: looks again at 15:04: the build"},
		"not able to start":     {Report{State: Failed, InTurn: true, Summary: "the disk is full"}, Failed, "the disk is full"},
		"done":                  {Report{State: Completed, Summary: "All fine"}, Completed, "All fine"},
		"at a limit":            {Report{State: NeedsInput, Waiting: WaitLimit, Summary: "limit reached"}, NeedsInput, "limit reached"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openStores(t, 1)[0]
			addSession(t, s, "a1", "one", "do it")
			release := hold(t, s, "a1")
			if err := s.Publish(t.Context(), "a1", tc.last); err != nil {
				t.Fatal(err)
			}
			if got := find(t, s, "a1"); got.State != tc.last.State || !got.Alive {
				t.Errorf("with its process it is %s, alive %v", got.State, got.Alive)
			}
			release()
			got := find(t, s, "a1")
			if got.State != tc.want || got.Summary != tc.says || got.Alive || got.Question != nil || got.CutOff != (tc.last.InTurn || tc.last.State == Working) {
				t.Errorf("without its process it is %s: %q, alive %v, question %v", got.State, got.Summary, got.Alive, got.Question)
			}
			if err := s.Launched(t.Context(), "a1"); err != nil {
				t.Fatal(err)
			}
			if got := find(t, s, "a1"); !got.Starting(time.Now()) || got.State != tc.last.State {
				t.Errorf("while a process starts it is %s, starting %v", got.State, got.Starting(time.Now()))
			}
		})
	}
}

// A process has the lease before it is up, also where one crashed before it.
func TestWhoTakesTheLeaseIsStartingUntilItIsUp(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")
	crash := hold(t, s, "a1")
	if err := errors.Join(s.Up(ctx, "a1", Process{PID: 42, Birth: "then", Socket: "old", Key: "old"}), s.Attached(ctx, "a1", "somewhere")); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.TakeSlot(ctx, "a1", 1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	crash() // without a word
	if err := s.Launched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if n := find(t, s, "a1"); !n.Starting(time.Now()) || n.Alive {
		t.Errorf("launched: alive %v, starting %v", n.Alive, n.Starting(time.Now()))
	}
	hold(t, s, "a1")
	if n := find(t, s, "a1"); !n.Starting(time.Now()) || !n.Alive || n.PID != 0 || n.Birth != "" || n.socket != "" || n.AttachedBy != "" {
		t.Errorf("with the lease: %+v", n)
	}
	addSession(t, s, "b1", "two", "do it")
	hold(t, s, "b1")
	if ok, err := s.TakeSlot(ctx, "b1", 1); !ok || err != nil {
		t.Errorf("the slot of the crashed process is still taken: %v, %v", ok, err)
	}
	if err := s.Up(ctx, "a1", Process{PID: 43, Birth: "now", Socket: "new", Key: "new"}); err != nil {
		t.Fatal(err)
	}
	if n := find(t, s, "a1"); n.Starting(time.Now()) || n.PID != 43 || n.Birth != "now" {
		t.Errorf("up: %+v", n)
	}
}

// Between acquiring the lease and forgetting the previous process after Down,
// the row still carries the old PID while its socket is empty; it is still starting.
func TestRestartingSessionIsStartingBeforeHoldClearsOldProcess(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")

	first := hold(t, s, "a1")
	if err := s.Up(ctx, "a1", Process{PID: 42, Birth: "then", Socket: "old", Key: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Down(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	first()

	if err := s.Launched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	unlock, err := config.TryLockDir(s.Dir("a1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)

	if n := find(t, s, "a1"); !n.Alive || n.PID != 42 || n.socket != "" || !n.Starting(time.Now()) {
		t.Fatalf("between TryLockDir and forgetProcess: alive=%v pid=%d socket=%q starting=%v, want starting=true",
			n.Alive, n.PID, n.socket, n.Starting(time.Now()))
	}
	if err := s.Up(ctx, "a1", Process{PID: 43, Birth: "now", Socket: "new", Key: "new"}); err != nil {
		t.Fatal(err)
	}
	if n := find(t, s, "a1"); n.Starting(time.Now()) {
		t.Errorf("after Up: starting=%v, want false", n.Starting(time.Now()))
	}
	// A duplicate Launched racing with an already-up session with a live socket
	// must not mark it as starting again.
	if err := s.Launched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if n := find(t, s, "a1"); n.Starting(time.Now()) {
		t.Errorf("after duplicate Launched with live socket: starting=%v, want false", n.Starting(time.Now()))
	}
}

func TestFindTakesAnIdANameOrTheStartOfAnId(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "abc111", "fix login", "x")
	addSession(t, s, "abd222", "abc111", "x")
	addSession(t, s, "eee333", "Docs", "x")
	addSession(t, s, "fff444", "docs", "x")
	for selector, want := range map[string]string{
		"abc111": "abc111", "FIX LOGIN": "abc111", "abd": "abd222", " eee333 ": "eee333",
		"ab": "several", "docs": "several", "": "no such", "zzz": "no such", "../abc111": "no such",
	} {
		n, err := s.Find(t.Context(), selector)
		if err != nil {
			n.ID = err.Error()
		}
		if !strings.HasPrefix(n.ID, want) {
			t.Errorf("%q finds %q, want %q", selector, n.ID, want)
		}
	}
}

func TestTheUserOrdersTheList(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	clock := time.Now()
	s.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	for _, id := range []string{"a", "b", "c", "d"} {
		addSession(t, s, id, id, "x")
	}
	order := func() string {
		t.Helper()
		all, err := s.List(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ids := ""
		for _, n := range all {
			ids += n.ID
		}
		return ids
	}
	if got := order(); got != "dcba" {
		t.Errorf("the newest is not first: %s", got)
	}
	if err := errors.Join(s.Swap(t.Context(), "d", "a"), s.Pin(t.Context(), "b", true), s.Rename(t.Context(), "c", "new")); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "bacd" || find(t, s, "new").ID != "c" {
		t.Errorf("order %s", got)
	}
	if err := s.Remove(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := order(); got != "bcd" {
		t.Errorf("order after removal %s", got)
	}
	if err := s.Rename(t.Context(), "a", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("renaming a removed session: %v", err)
	}
}

// Each message arrives once, whoever asks for it.
func TestOneMessageGoesToOneTaker(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 6)
	addSession(t, stores[0], "a1", "one", "message 0")
	want := []string{"message 0"}
	for i := range 40 {
		text := "message " + string(rune('A'+i))
		want = append(want, text)
		if err := stores[i%3].Send(t.Context(), "a1", Message{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var got []string
	var takers sync.WaitGroup
	for _, s := range stores {
		takers.Go(func() {
			for {
				m, ok, err := s.Take(t.Context(), "a1", "", 0)
				if err != nil {
					t.Error(err)
				}
				if !ok || err != nil {
					return
				}
				mu.Lock()
				got = append(got, m.Text)
				mu.Unlock()
			}
		})
	}
	takers.Wait()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("took %d messages %q, want %d", len(got), got, len(want))
	}
}

// A process died after it took a message: whether the message is sent again
// depends on whether the transcript was saved with it.
func TestAMessageSurvivesTheProcessThatTookIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		saved   int64
		settled bool
		want    string
	}{
		"before the transcript was saved": {7, false, "do it, next"},
		"after it was saved":              {8, false, "next"},
		"after it was settled":            {7, true, "next"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openStores(t, 1)[0]
			addSession(t, s, "a1", "one", "do it")
			if m, ok, err := s.Take(t.Context(), "a1", "", 7); !ok || err != nil || m.Text != "do it" {
				t.Fatalf("took %v %v %v", m, ok, err)
			}
			if tc.settled {
				if err := s.Settle(t.Context(), "a1"); err != nil {
					t.Fatal(err)
				}
			}
			image := llm.Image{MediaType: "image/png", Data: []byte{1, 2, 3}}
			if err := s.Send(t.Context(), "a1", Message{Text: "next", Images: []llm.Image{image}}); err != nil {
				t.Fatal(err)
			}
			if err := s.Recover(t.Context(), "a1", tc.saved); err != nil {
				t.Fatal(err)
			}
			taken := takeAll(t, s, "a1", tc.saved)
			var got []string
			for _, m := range taken {
				got = append(got, m.Text)
			}
			if strings.Join(got, ", ") != tc.want {
				t.Fatalf("sent again: %q, want %q", got, tc.want)
			}
			last := taken[len(taken)-1]
			if len(last.Images) != 1 || !slices.Equal(last.Images[0].Data, image.Data) {
				t.Errorf("its image came as %v", last.Images)
			}
		})
	}
}

// A process that wants to end and a message that comes at the same time: either the
// process stays, or whoever sent the message sees that nobody will read it.
func TestNoMessageGoesToAProcessThatEnds(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 2)
	for i := range 30 {
		id := fmt.Sprint("s", i)
		if err := stores[0].Create(t.Context(), Session{ID: id, Launch: json.RawMessage(`{}`)}, nil); err != nil {
			t.Fatal(err)
		}
		defer hold(t, stores[0], id)()
		if err := stores[0].Up(t.Context(), id, Process{PID: 1, Socket: "socket", Key: "key"}); err != nil {
			t.Fatal(err)
		}
		var both sync.WaitGroup
		var rests, reachable bool
		both.Go(func() {
			var err error
			if rests, err = stores[0].Rest(t.Context(), id); err != nil {
				t.Error(err)
			}
		})
		both.Go(func() {
			if err := stores[1].Send(t.Context(), id, Message{Text: "hello"}); err != nil {
				t.Error(err)
			}
			n, err := stores[1].Find(t.Context(), id)
			if err != nil {
				t.Error(err)
			}
			reachable = n.socket != ""
		})
		both.Wait()
		if rests == reachable {
			t.Fatalf("the process ends: %v, and the sender reaches it: %v", rests, reachable)
		}
	}
	if err := stores[0].Pin(t.Context(), "s0", true); err != nil {
		t.Fatal(err)
	}
	takeAll(t, stores[0], "s0", 0)
	if ok, err := stores[0].Rest(t.Context(), "s0"); ok || err != nil {
		t.Errorf("a pinned session rests: %v, %v", ok, err)
	}

	// The process took one after it had looked whether it is idle.
	addSession(t, stores[0], "b1", "one", "do it")
	takeAll(t, stores[0], "b1", 0)
	if ok, err := stores[0].Rest(t.Context(), "b1"); ok || err != nil {
		t.Errorf("a session rests while it works on a message: %v, %v", ok, err)
	}
	if err := stores[0].Settle(t.Context(), "b1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := stores[0].Rest(t.Context(), "b1"); !ok || err != nil {
		t.Errorf("a session does not rest although all is done: %v, %v", ok, err)
	}
}

func TestAQuestionIsAnsweredOnce(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 4)
	s := stores[0]
	addSession(t, s, "a1", "one", "do it")
	if _, ok, err := s.Take(t.Context(), "a1", "", 0); !ok || err != nil {
		t.Fatal(ok, err)
	}
	asks := func(id string) {
		t.Helper()
		r := Report{State: NeedsInput, Waiting: WaitQuestion, InTurn: true, Question: &Question{ID: id, Parts: []QuestionPart{{Text: "Which?"}}}}
		if err := s.Publish(t.Context(), "a1", r); err != nil {
			t.Fatal(err)
		}
	}
	asks("q1")
	var mu sync.Mutex
	kept := 0
	var users sync.WaitGroup
	for _, s := range stores {
		users.Go(func() {
			err := s.Send(t.Context(), "a1", Message{Text: "2", QuestionID: "q1"})
			if err != nil && !errors.Is(err, ErrAnswered) {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				kept++
			}
		})
	}
	users.Wait()
	if kept != 1 {
		t.Errorf("%d answers were kept", kept)
	}
	if err := s.Send(t.Context(), "a1", Message{Text: "no", QuestionID: "q1"}); !errors.Is(err, ErrAnswerWaits) {
		t.Errorf("an answer while another one waits: %v", err)
	}
	if err := s.Send(t.Context(), "a1", Message{Text: "and then this"}); err != nil {
		t.Fatal(err)
	}
	if m, ok, err := s.Take(t.Context(), "a1", "q0", 1); ok || err != nil {
		t.Errorf("another question took %v, %v", m, err)
	}
	if m, ok, err := s.Take(t.Context(), "a1", "q1", 1); !ok || m.Text != "2" || err != nil {
		t.Errorf("the question took %v %v %v", m, ok, err)
	}
	if m, ok, err := s.Take(t.Context(), "a1", "q1", 1); ok || err != nil {
		t.Errorf("the question took a second answer %v, %v", m, err)
	}
	if err := s.Send(t.Context(), "a1", Message{Text: "no", QuestionID: "q1"}); !errors.Is(err, ErrAnswered) || errors.Is(err, ErrAnswerWaits) {
		t.Errorf("an answer after one that is taken: %v", err)
	}
	asks("q2")
	if err := s.Send(t.Context(), "a1", Message{Text: "3", QuestionID: "q1"}); !errors.Is(err, ErrAnswered) {
		t.Errorf("an answer to an old question: %v", err)
	}
}

func TestTurnsShareTheSlots(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	leases := map[string]func(){}
	for _, id := range []string{"a", "b", "c", "d"} {
		addSession(t, s, id, id, "x")
		leases[id] = hold(t, s, id)
	}
	take := func(id string, want bool) {
		t.Helper()
		if ok, err := s.TakeSlot(t.Context(), id, 2); ok != want || err != nil {
			t.Errorf("%s got a slot: %v, %v; want %v", id, ok, err, want)
		}
	}
	take("a", true)
	take("b", true)
	take("c", false)
	take("d", false)
	leases["a"]() // its process died and could not give the slot back
	take("d", false)
	take("c", true)
	take("d", false)
	if err := s.GiveSlot(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	take("b", false) // d asked before it
	take("d", true)
}

func TestEventsTellOnlyChanges(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "a1", "one", "do it")
	ctx := context.WithoutCancel(t.Context())
	err := errors.Join(
		s.Up(ctx, "a1", Process{PID: 42, Socket: "sock", Key: "key"}),
		s.Publish(ctx, "a1", Report{State: Working, InTurn: true, Summary: "a"}),
		s.Publish(ctx, "a1", Report{State: Working, InTurn: true, Summary: "b"}),
		s.Attached(ctx, "a1", "ttys001"),
		s.Attached(ctx, "a1", ""),
		s.Publish(ctx, "a1", Report{State: NeedsInput, Waiting: WaitPermission, InTurn: true}),
		s.Publish(ctx, "a1", Report{State: Completed, Result: "done"}),
		s.Publish(ctx, "a1", Report{State: Completed}),
	)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.Events(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, strings.TrimSpace(e.Kind+" "+e.Detail))
	}
	want := []string{"created mode default", "started process 42", "state queued to working", "attached ttys001", "detached",
		"state working to needs_input, waits for permission", "state needs_input to completed"}
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if n := find(t, s, "a1"); n.Result != "done" {
		t.Errorf("the last result is %q", n.Result)
	}
	for range maxEvents + 20 {
		if err := s.Attached(ctx, "a1", "x"); err != nil {
			t.Fatal(err)
		}
	}
	if events, err = s.Events(ctx, "a1"); len(events) != maxEvents || err != nil {
		t.Errorf("%d events are kept, %v", len(events), err)
	}
}

// Work that went on beside the conversation ends with the process, too.
func TestADeadProcessHasNoWorkBeside(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "a1", "one", "do it")
	release := hold(t, s, "a1")
	if err := s.Publish(t.Context(), "a1", Report{State: Working, Summary: "at work: task-1"}); err != nil {
		t.Fatal(err)
	}
	if n := find(t, s, "a1"); n.State != Working {
		t.Errorf("alive it is %s", n.State)
	}
	release()
	if n := find(t, s, "a1"); n.State != Stopped || !strings.HasPrefix(n.Summary, "its process ended") {
		t.Errorf("dead it is %s: %s", n.State, n.Summary)
	}
}

// kode stop kills a process that does not answer, which then has not said that its
// turn is over.
func TestAKilledTurnIsNotedAsStopped(t *testing.T) {
	t.Parallel()
	stores := openStores(t, 2)
	addSession(t, stores[0], "a1", "one", "do it")
	release := hold(t, stores[0], "a1")
	if err := stores[0].Up(t.Context(), "a1", Process{PID: 4242, Birth: "1", Socket: "/nonexistent/s", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := stores[0].Publish(t.Context(), "a1", Report{State: Working, InTurn: true, Summary: "Editing guide.md"}); err != nil {
		t.Fatal(err)
	}
	for _, alive := range []bool{true, false} {
		if !alive {
			release()
		}
		if err := stores[1].WorkStopped(t.Context(), "a1"); err != nil {
			t.Fatal(err)
		}
		if row := find(t, stores[1], "a1"); row.InTurn != alive || (row.Summary == "stopped by you") == alive {
			t.Errorf("process alive %v: in a turn %v, %q", alive, row.InTurn, row.Summary)
		}
	}
}

// AsksFor holds the id of the open approval or question, and clears once it closes or the process dies.
func TestSessionAsksForFollowsTheOpenQuestion(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "a1", "one", "do it")
	release := hold(t, s, "a1")
	if err := s.Publish(t.Context(), "a1", Report{State: NeedsInput, Waiting: WaitPermission, InTurn: true, AsksFor: "p1"}); err != nil {
		t.Fatal(err)
	}
	if row := find(t, s, "a1"); row.AsksFor != "p1" {
		t.Errorf("for an approval: AsksFor = %q, want p1", row.AsksFor)
	}
	if err := s.Publish(t.Context(), "a1", Report{State: NeedsInput, Waiting: WaitQuestion, InTurn: true, Question: &Question{ID: "q2", Parts: []QuestionPart{{Text: "Which?"}}}}); err != nil {
		t.Fatal(err)
	}
	if row := find(t, s, "a1"); row.AsksFor != "q2" {
		t.Errorf("for a question: AsksFor = %q, want q2", row.AsksFor)
	}
	release()
	if row := find(t, s, "a1"); row.AsksFor != "" || row.Question != nil {
		t.Errorf("after the process died: AsksFor = %q, Question = %+v", row.AsksFor, row.Question)
	}
	release = hold(t, s, "a1")
	defer release()
	if err := s.Publish(t.Context(), "a1", Report{State: NeedsInput, Waiting: WaitPermission, InTurn: true, AsksFor: "p3"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(t.Context(), "a1", Report{State: Working, InTurn: true}); err != nil {
		t.Fatal(err)
	}
	if row := find(t, s, "a1"); row.AsksFor != "" {
		t.Errorf("after it closed: AsksFor = %q", row.AsksFor)
	}
}
