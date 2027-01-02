package main

import (
	"bytes"
	"database/sql"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// swarmRig is a project and a model for sessions with a team.
type swarmRig struct {
	t         *testing.T
	model     *teamModel
	home, dir string
}

func newSwarmRig(t *testing.T, tui string, play func(who, last string) (calls, text string)) *swarmRig {
	t.Helper()
	model := &teamModel{asked: map[string][]modelRequest{}, play: play}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	r := &swarmRig{t: t, model: model}
	r.home, r.dir = newTUITestRepo(t, srv.URL, "ui:\n  tui: "+tui+"\n  prompt_suggestions: off\n")
	return r
}

func (r *swarmRig) open(resume string) (send func(string), out *lockedTestBuf, end func()) {
	r.t.Helper()
	return openSession(r.t, cliOptions{CWD: r.dir, HomeDir: r.home, ResumeSession: resume})
}

// stateDB is the path of the database of the project.
func (r *swarmRig) stateDB() string {
	r.t.Helper()
	found, err := filepath.Glob(filepath.Join(r.home, "projects", "*", "state.db"))
	if err != nil || len(found) != 1 {
		r.t.Fatalf("state.db: %q, %v", found, err)
	}
	return found[0]
}

func (r *swarmRig) query(ask func(db *sql.DB) error) {
	r.t.Helper()
	lazy := sqlite.NewLazy(r.stateDB(), allStateMigrations())
	defer func() { _ = lazy.Close() }()
	db, err := lazy.DB(r.t.Context())
	if err == nil {
		err = ask(db)
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

var ansiSequence = regexp.MustCompile(`\x1b\[[0-9;?>]*[a-zA-Z]`)

// plainOutput is what out shows, on one line.
func plainOutput(s string) string {
	return strings.Join(strings.Fields(ansiSequence.ReplaceAllString(s, " ")), " ")
}

func waitForPlain(t *testing.T, out *lockedTestBuf, want string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(plainOutput(out.String()), want); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			got := plainOutput(out.String())
			t.Fatalf("no %q in\n%s", want, got[max(0, len(got)-1500):])
		}
	}
}

// What a member found often looks like a secret itself.
func TestEvidenceWithASecretLeavesTheBoardReadable(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who != "lead" && strings.Contains(last, "Task 1 of the team's board") {
			return toolCallJSON(0, "task_complete", map[string]any{"id": 1, "evidence": []string{`auth.go:12 has a hard-coded token = "abcdefghijk1234567"`}}), ""
		}
		return "", ""
	})
	send, out, end := r.open("")
	send("/swarm look at this\r")
	r.model.wait(t, "lead", 3) // woken by the mail
	send("/swarm status\r")
	waitForPlain(t, out, "1. Look one [completed")
	waitForPlain(t, out, "2. Look two [completed")
	end()
}

func TestATeamIsFoundAfterKodeWasKilledInTheFirstTurn(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who == "lead" && strings.HasPrefix(last, "started one") {
			<-release // the lead still thinks
			return "", "fine"
		}
		return "", ""
	})
	send, _, end := r.open("")
	send("/swarm look at this\r")
	r.model.wait(t, "one", 2)
	r.model.wait(t, "two", 2)
	// What is on the disk now is all that a killed kode leaves behind.
	killed := *r
	killed.home = filepath.Join(t.TempDir(), "home")
	if err := os.CopyFS(killed.home, os.DirFS(r.home)); err != nil {
		t.Fatal(err)
	}
	close(release)
	end()

	send, out, end := killed.open("latest")
	waitForPlain(t, out, "the team of this session has done all its tasks")
	waitForPlain(t, out, "look at this")
	send("/swarm status\r")
	waitForPlain(t, out, "2. Look two [completed")
	end()
}

func TestASessionWithATeamKeepsItsPrefix(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", nil)
	send, _, end := r.open("")
	send("/swarm look at this\r")
	r.model.wait(t, "lead", 3)
	end()
	_, out, end := r.open("latest")
	waitForPlain(t, out, "the team of this session has done all its tasks")
	if got := plainOutput(out.String()); !strings.Contains(got, "resumed session") || strings.Contains(got, "rebuilt") {
		t.Errorf("resumed with\n%s", got)
	}
	end()
}

func TestATeamStaysWithItsSession(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "fullscreen", nil)
	send, out, end := r.open("")
	send("/swarm look at this\r")
	r.model.wait(t, "lead", 3)
	send("/fork\r")
	waitForPlain(t, out, "end it with /swarm stop first")

	send("\x1b[B")
	waitForPlain(t, out, "two idle")
	send("\x1b")
	greeted := func() int { return strings.Count(plainOutput(out.String()), "kode dev · cwd:") }
	first := greeted()
	send("/help\r") // longer than the window: the greeting is out of view
	waitForPlain(t, out, "commands:")
	send("/clear\r")
	waitForPlain(t, out, "conversation history cleared")
	if greeted() == first {
		t.Error("after /clear the old conversation is still in view")
	}
	cleared := len(out.String())
	// ↓ opens the list of sub-agents when there are any. The box may not take
	// keys yet, so it is pressed more than once.
	for range 10 {
		send("\x1b[B")
		time.Sleep(20 * time.Millisecond)
	}
	send("still there?\r")
	r.model.wait(t, "lead", 4)
	if got := plainOutput(out.String()[cleared:]); strings.Contains(got, "enter to open") {
		t.Errorf("the members are still listed:\n%s", got)
	}
	end()
}

func TestTheLimitsAreShownAtTheStart(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) { return "", who + " is done" })
	send, out, end := r.open("")
	send("/swarm members=2 usd=1.5 minutes=30 look at this\r")
	waitForPlain(t, out, "at most 2 members; it pauses at $1.50, 10M input tokens, 30 minutes of work")
	waitForPlain(t, out, "the price of test-main is not known")
	end()
}

func TestALimitPausesTheTeamUntilItIsRaised(t *testing.T) {
	t.Parallel()
	var finish atomic.Bool
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who != "lead" && !finish.Load() {
			return toolCallJSON(0, "task_list", map[string]any{}), "" // on and on
		}
		return "", ""
	})
	appendConfig(t, r.home, "team:\n  max_input_tokens: 8000\n") // 1000 for each request
	send, out, end := r.open("")
	send("/swarm look at this\r")
	waitForPlain(t, out, "the team pauses: ")
	waitForPlain(t, out, "of 8000 input tokens; it interrupted ")
	waitForPlain(t, out, "the lead says how far the team got")
	waitForPlain(t, out, "Do not do that work yourself") // the lead has read it
	asked := func() int { return len(r.model.requests("one")) + len(r.model.requests("two")) }
	before := asked()
	send("/swarm resume\r")
	waitForPlain(t, out, "set a higher limit, as in /swarm resume usd=<amount>")
	send("/swarm status\r")
	waitForPlain(t, out, "Look one [in_progress")
	if after := asked(); after != before || after > 10 { // each may have sent one more before it was told to stop
		t.Errorf("the members made %d requests, %d after the pause", after, after-before)
	}
	finish.Store(true)
	send("/swarm resume tokens=900000\r")
	waitForPlain(t, out, "the team goes on; it pauses at 900k input tokens")
	waitForPlain(t, out, "2 of 2 working")
	end()
}

// stallingBuf is a terminal that stands still as a text comes, until goOn is closed.
type stallingBuf struct {
	lockedTestBuf
	at            string
	reached, goOn chan struct{}
	once          sync.Once
}

func (b *stallingBuf) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(b.at)) {
		b.once.Do(func() { close(b.reached); <-b.goOn })
	}
	return b.lockedTestBuf.Write(p)
}

// Mail begins a turn of the lead, and more comes before the model is asked. The lead reads it in the order in
// which it was written: what came last stood in front, so that a team that was paused seemed to go on.
func TestTheLeadReadsItsMailInOrder(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", nil)
	out := &stallingBuf{at: " nothing to do", reached: make(chan struct{}), goOn: make(chan struct{})}
	in, typed := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runApp(t.Context(), cliOptions{CWD: r.dir, HomeDir: r.home, Terminal: smallTTY{100, 30}, OutputTerminal: true}, in, out, io.Discard)
	}()
	_, _ = io.WriteString(typed, "/swarm look at this\r")
	<-out.reached
	r.query(func(db *sql.DB) error {
		_, err := db.ExecContext(t.Context(), `INSERT INTO team_messages (run_id, sender, recipient, kind, body, dedupe_key, created_at)
			SELECT id, 'kode', 'lead', 'task_update', 'the team is paused', 'later', 0 FROM team_runs`)
		return err
	})
	close(out.goOn)
	mail := r.model.wait(t, "lead", 3)[2].last
	var numbers []int
	for _, found := range regexp.MustCompile(`Message (\d+) from`).FindAllStringSubmatch(mail, -1) {
		n, _ := strconv.Atoi(found[1])
		numbers = append(numbers, n)
	}
	if len(numbers) < 2 || !slices.IsSorted(numbers) || !strings.Contains(mail, "the team is paused") || !strings.HasSuffix(mail, typedByNobody) {
		t.Errorf("the lead reads the messages %v:\n%s", numbers, mail)
	}
	_, _ = io.WriteString(typed, "\x04")
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// Mail that is in no saved conversation has to be there after a crash.
func TestMailIsUnreadUntilTheSessionIsSaved(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who != "lead" {
			<-release
		}
		return "", ""
	})
	send, out, end := r.open("")
	send("/swarm look at this\r")
	waitForPlain(t, out, "lead ends its turn")
	change := func(stmt string) {
		r.query(func(db *sql.DB) error {
			_, err := db.ExecContext(t.Context(), stmt)
			return err
		})
	}
	unread := func() (n int) {
		r.query(func(db *sql.DB) error {
			return db.QueryRowContext(t.Context(), `SELECT count(*) FROM team_messages WHERE recipient = 'lead' AND delivered_at IS NULL`).Scan(&n)
		})
		return n
	}
	change(`CREATE TRIGGER full BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`)
	close(release)
	r.model.wait(t, "lead", 3)
	waitForPlain(t, out, "session not saved")
	send("/swarm status\r") // runs once the turn is over
	waitForPlain(t, out, "all together, with the lead")
	if n := unread(); n != 2 {
		t.Errorf("%d messages are unread, although the conversation with both is not saved", n)
	}
	change(`DROP TRIGGER full`)
	send("and now?\r")
	r.model.wait(t, "lead", 4)
	for deadline := time.Now().Add(30 * time.Second); unread() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the mail is never read")
		}
	}
	end()
}

// An ordinary session was saved at the end of a turn only. One in auto mode may
// last the night, and kode may be killed in it.
func TestASessionIsSavedInTheMiddleOfATurn(t *testing.T) {
	t.Parallel()
	for every, want := range map[time.Duration]int{time.Nanosecond: 3, time.Hour: 1} { // what the user said at once
		var steps, saved atomic.Int32
		var r *swarmRig
		r = newSwarmRig(t, "classic", func(string, string) (calls, text string) {
			if steps.Add(1) == 1 {
				return toolCallJSON(0, "glob", map[string]any{"pattern": "*.go"}), ""
			}
			r.query(func(db *sql.DB) error { // what the next process would find
				var n int
				err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM session_messages").Scan(&n)
				saved.Store(int32(n))
				return err
			})
			return "", "all looked at"
		})
		send, out, end := openSession(t, cliOptions{CWD: r.dir, HomeDir: r.home, SaveEvery: every})
		send("look around\r")
		waitForPlain(t, out, "all looked at")
		if n := int(saved.Load()); n != want {
			t.Errorf("saved every %s, %d messages of the turn are there before its last step, want %d", every, n, want)
		}
		end()
	}
}

// The members work while their lead does. The line under its answer is about its own turn, and so are the
// turns in /recap, which names what the team took beside them: they were counted twice.
func TestTheLineOfTheLeadDoesNotCountTheMembers(t *testing.T) {
	t.Parallel()
	var r *swarmRig
	started := make(chan struct{})
	r = newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who == "lead" && strings.Contains(last, "tarted one, two") {
			<-started
			for end := time.Now().Add(20 * time.Second); len(r.model.requests("one"))+len(r.model.requests("two")) < 4 && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
		}
		return "", ""
	})
	send, out, end := r.open("")
	close(started)
	send("/swarm look at this\r")
	waitForPlain(t, out, "in 2k (")
	waitForPlain(t, out, "have nothing to do")
	end()
}

func TestTeamAtLimitStaysLimitedAfterRestart(t *testing.T) {
	t.Parallel()
	var finish atomic.Bool
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who != "lead" && !finish.Load() {
			return toolCallJSON(0, "task_list", map[string]any{}), ""
		}
		return "", ""
	})
	appendConfig(t, r.home, "team:\n  max_input_tokens: 8000\n")
	send, out, end := r.open("")
	send("/swarm look at this\r")
	waitForPlain(t, out, "the team pauses: ")
	waitForPlain(t, out, "Do not do that work yourself")
	end()

	send, out, end = r.open("latest")
	waitForPlain(t, out, "the team of this session is paused at its limit: /swarm resume with a higher limit lets it go on")
	send("/swarm resume\r")
	waitForPlain(t, out, "set a higher limit, as in /swarm resume usd=<amount>")
	finish.Store(true)
	send("/swarm resume tokens=900000\r")
	waitForPlain(t, out, "the team goes on; it pauses at 900k input tokens")
	waitForPlain(t, out, "2 of 2 working")
	end()
}

func TestLeadReadRetriesAfterDBError(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who != "lead" {
			<-release
		}
		return "", ""
	})
	send, out, end := r.open("")
	send("/swarm look at this\r")
	waitForPlain(t, out, "lead ends its turn")
	change := func(stmt string) {
		r.query(func(db *sql.DB) error {
			_, err := db.ExecContext(t.Context(), stmt)
			return err
		})
	}
	unread := func() (n int) {
		r.query(func(db *sql.DB) error {
			return db.QueryRowContext(t.Context(), `SELECT count(*) FROM team_messages WHERE recipient = 'lead' AND delivered_at IS NULL`).Scan(&n)
		})
		return n
	}
	change(`CREATE TRIGGER fail_lead_read BEFORE UPDATE OF delivered_at ON team_messages WHEN OLD.recipient = 'lead' BEGIN SELECT RAISE(ABORT, 'disk error'); END`)
	close(release)
	r.model.wait(t, "lead", 3)
	waitForPlain(t, out, "the mail of the team: ")
	if n := unread(); n != 2 {
		t.Fatalf("%d lead messages unread after failed LeadRead, want 2", n)
	}
	change(`DROP TRIGGER fail_lead_read`)
	send("and now?\r")
	r.model.wait(t, "lead", 4)
	for deadline := time.Now().Add(10 * time.Second); unread() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("LeadRead was never retried after DB error: %d unread", unread())
		}
	}
	end()
}
