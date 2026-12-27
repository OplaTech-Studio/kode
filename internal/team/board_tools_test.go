package team_test

import (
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
	if mail := r.waitLead(); !strings.Contains(mail, "worked on task 1") {
		t.Errorf("after bob has it the lead reads %q", mail)
	}
	if got := do("team_result", `{"command":" go test ./... "}`, false); got != "handed in, after go test ./..." {
		t.Errorf("the result: %q", got)
	}
	none := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return nil }}
	if res, err := none.Execute(t.Context(), "team_status", nil); err != nil || !res.IsError || !strings.Contains(res.Content, "/swarm") {
		t.Errorf("without a team: %+v, %v", res, err)
	}
}
