package team_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// A member gets stuck and says so, and the lead hands its task to another one. All
// of it goes through the tools as a model calls them.
func TestATaskThatIsStuckGoesToAnotherMember(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(name string, conversation []llm.Message) (llm.Message, error) {
		last := conversation[len(conversation)-1]
		switch {
		case name == "bob":
			return dutiful(name, conversation)
		case last.Role == llm.RoleUser && strings.Contains(last.Content, "Task 1"):
			return call("task_get", obj{"id": 1})
		case strings.Contains(last.Content, "the schema of the orders"):
			return call("task_claim", obj{"id": 2})
		case strings.Contains(last.Content, "task 2 waits for 1"):
			return call("task_update", obj{"id": 1, "state": "blocked", "note": "which columns?"})
		}
		return say("ann waits")
	})
	addTask(t, r.store, team.NewTask{Title: "schema", Description: "the schema of the orders"})
	addTask(t, r.store, team.NewTask{Title: "handler", Description: "reads them", DependsOn: []int{1}})
	r.spawn("ann")
	if mail := r.waitLead(); !strings.Contains(mail, "Task 1 is blocked: which columns?") {
		t.Fatalf("the lead reads %q", mail)
	}

	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	do := func(tool, args string, fails bool) string {
		t.Helper()
		res, err := lead.Execute(t.Context(), tool, []byte(args))
		if err != nil || res.IsError != fails {
			t.Fatalf("%s %s: %+v, %v", tool, args, res, err)
		}
		return res.Content
	}
	if got := do("task_get", `{"id":1}`, false); !strings.Contains(got, "which columns?") || !strings.Contains(got, "ann") {
		t.Errorf("the task that is stuck: %s", got)
	}
	do("task_get", `{"id":9}`, true)
	do("task_get", `{"id":"one"}`, true)
	do("task_update", `{"id":1,"owner":"@carol"}`, true) // nobody has that name
	r.spawn("bob")
	do("task_update", `{"id":1,"owner":"@bob","note":"the columns of the invoice"}`, false)
	for !strings.Contains(r.waitLead(), "worked on task 1") {
		continue // it is woken for ann, too, whose mail it has read
	}
	if got := do("team_result", `{"command":" go test ./... "}`, false); got != "handed in, after go test ./..." {
		t.Errorf("the result: %q", got)
	}
	none := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return nil }}
	if res, err := none.Execute(t.Context(), "team_status", nil); err != nil || !res.IsError || !strings.Contains(res.Content, "/swarm") {
		t.Errorf("without a team: %+v, %v", res, err)
	}
}

// Models fill in the fields that they mean to leave out. A blank one changes nothing.
func TestBlankFieldsOfACallChangeNothing(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		`{"id":1,"state":"cancelled","owner":"","note":""}`:      "1:cancelled/a",
		`{"id":1,"state":"failed","owner":"","note":"no key"}`:   "1:failed/a",
		`{"id":1,"state":"","owner":"","note":"it takes long"}`:  "1:claimed/a",
		`{"id":1,"state":"","owner":"@b","note":""}`:             "1:claimed/b",
		`{"id":1,"owner":""}`:                                    "1:ready/", // as the tool says
		`{"id":1,"owner":"","note":"a has enough to do"}`:        "1:ready/",
		`{"id":1,"state":"","owner":"","note":""}`:               "nothing to change",
		`{"id":1,"state":null,"owner":"","note":""}`:             "nothing to change",
		`{"id":1,"state":null,"owner":null,"note":"it goes on"}`: "1:claimed/a",
		`{"id":1,"state":null,"owner":"b","note":null}`:          "1:claimed/b",
		`{"id":1,"state":7,"owner":"b"}`:                         "state: ",
		`{"id":1}`:                                               "nothing to change",
		`{"id":1,"state":"in_progress","owner":"b"}`:             "cancelled, failed or blocked",
	} {
		t.Run(args, func(t *testing.T) {
			t.Parallel()
			r := newCrewRig(t, team.Limits{}, dutiful)
			for _, name := range []string{"a", "b"} {
				must(t, r.store.PutMember(t.Context(), runID, name, team.MemberSpec{Role: "reviews"}))
			}
			addTask(t, r.store, team.NewTask{Title: "look", Owner: "a"})
			got, failed := r.leadCalls(t, "task_update", args)
			if failed != !strings.HasPrefix(want, "1:") {
				t.Fatalf("it says %q", got)
			}
			if failed {
				if !strings.Contains(got, want) {
					t.Errorf("it says %q", got)
				}
				want = "1:claimed/a"
			}
			wantStates(t, r.store, want)
		})
	}

	r := newCrewRig(t, team.Limits{}, func(string, []llm.Message) (llm.Message, error) { return say("done") })
	if got, failed := r.leadCalls(t, "team_spawn", `{"members":[{"name":"ann","role":"reads","agent":"","model":"","owns":[""],"runs_commands":false}]}`); failed || !strings.Contains(got, "They own nothing and can change no file") {
		t.Errorf("a member that owns nothing: %q", got)
	}
	if got, failed := r.leadCalls(t, "team_message", `{"to":"ann","message":"go on","owns":[""]}`); failed || got != "sent" {
		t.Errorf("a message that gives nothing: %q", got)
	}
	if got, failed := r.leadCalls(t, "task_create", `{"tasks":[{"title":"look","description":"at it","owner":"","depends_on":[],"accept":[""]}]}`); failed {
		t.Errorf("a task for anybody: %q", got)
	}
	if got, failed := r.leadCalls(t, "task_complete", `{"id":1,"evidence":["", " "],"no_evidence":""}`); !failed || !strings.Contains(got, "say what shows that it is done") {
		t.Errorf("without evidence: %q", got)
	}
}

// A team began at the last commit, and the lead did not hear that its members worked on files
// that the user had changed since. What they made then did not fit.
func TestTheLeadHearsWhatItsMembersDoNotSee(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(string, []llm.Message) (llm.Message, error) { return say("done") })
	r.missing = "app.py, new.py and 2 more"
	spawn := func(name, owns string) string {
		t.Helper()
		got, failed := r.leadCalls(t, "team_spawn", `{"members":[{"name":"`+name+`","role":"works","owns":[`+owns+`]}]}`)
		if failed {
			t.Fatal(got)
		}
		return got
	}
	if got := spawn("ann", `"app.py"`); !strings.Contains(got, "without what is not committed in the checkout: app.py, new.py and 2 more. They do not see that") {
		t.Errorf("the lead hears %q", got)
	}
	if got := spawn("bob", ""); strings.Contains(got, "new.py") {
		t.Errorf("one who reads in the checkout sees all: %q", got)
	}
}

// A member that could not be started was on the list of the team all the same. Its tasks were
// taken, nobody did them, and nobody said so.
func TestAMemberThatIsRefusedGetsNoTasks(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, dutiful)
	r.refuses = errors.New("this folder has no git history")
	if got, failed := r.leadCalls(t, "team_spawn", `{"members":[{"name":"ann","role":"works","owns":["app.py"]}]}`); !failed || !strings.Contains(got, "ann was not started: this folder") {
		t.Fatalf("it is started: %q", got)
	}
	if got, failed := r.leadCalls(t, "task_create", `{"tasks":[{"title":"look","description":"at it","owner":"ann"}]}`); !failed || !strings.Contains(got, `no member "ann"`) {
		t.Errorf("it gets a task: %q", got)
	}
}

// Nobody takes up a task that waits for one which is cancelled, and nobody said so.
func TestATaskThatCanNeverBeginIsNamed(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, dutiful)
	addTask(t, r.store, team.NewTask{Title: "schema"})
	addTask(t, r.store, team.NewTask{Title: "handler", DependsOn: []int{1}})
	addTask(t, r.store, team.NewTask{Title: "page"})
	if got, failed := r.leadCalls(t, "task_update", `{"id":3,"state":"cancelled"}`); failed || strings.Contains(got, "begin") {
		t.Errorf("one that nobody waits for: %q", got)
	}
	if got, failed := r.leadCalls(t, "task_update", `{"id":1,"state":"cancelled"}`); failed || !strings.Contains(got, "Nobody can begin 2, which waits for it") {
		t.Errorf("the lead hears %q", got)
	}
}

// leadCalls runs a tool as the model of the lead calls it.
func (r *crewRig) leadCalls(t *testing.T, tool, args string) (says string, failed bool) {
	t.Helper()
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	res, err := lead.Execute(t.Context(), tool, []byte(args))
	must(t, err)
	return res.Content, res.IsError
}
