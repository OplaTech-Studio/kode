package team_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// Under a step of the team stands what came of it, and never the orders that the model gets with it.
func TestWhatCameOfAStepIsSaidForAPerson(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(string, []llm.Message) (llm.Message, error) { return say("wait") })
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	member := func(name, role string, owns ...string) obj {
		return obj{"name": name, "role": role, "owns": append([]string{}, owns...)}
	}
	for _, step := range []struct {
		tool string
		args obj
		want string
	}{
		{"team_spawn", obj{"members": []obj{member("an", "You read."), member("binh", "You read.")}}, "Started 2 members: an, binh · they only read"},
		{"task_create", obj{"tasks": []obj{{"title": "the cart", "description": "x", "owner": "nobody else"}}}, ""},
		{"task_create", obj{"tasks": []obj{{"title": "the cart", "description": "x"}, {"title": "the payment", "description": "y", "depends_on": []int{1}}}}, "Added 2 tasks"},
		{"task_get", obj{"id": 2}, "the payment · waiting"},
		{"task_update", obj{"id": 2, "state": "blocked", "note": "which bank?"}, "Task 2 is blocked: which bank?"},
		{"task_update", obj{"id": 2, "owner": "@an"}, "Task 2 is for an now"},
		{"team_message", obj{"to": "an", "message": "go on"}, "Sent"},
	} {
		args, err := json.Marshal(step.args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := lead.Execute(t.Context(), step.tool, args)
		if err != nil || res.IsError != (step.want == "") || !res.IsError && res.Summary != step.want {
			t.Errorf("%s says %q, want %q (%v, %v)", step.tool, res.Summary, step.want, res.Content, err)
		}
	}
	res, err := lead.Execute(t.Context(), "team_status", []byte("{}"))
	if err != nil || !strings.HasPrefix(res.Summary, "2 tasks, ") || !strings.HasSuffix(res.Summary, " of 2 members at work") {
		t.Errorf("the state of the team is %q, %v", res.Summary, err)
	}
}

func TestWhoOnlyReadsIsNamed(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, func(string, []llm.Message) (llm.Message, error) { return say("wait") })
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	res, err := lead.Execute(t.Context(), "team_spawn", []byte(`{"members":[{"name":"an","role":"x","owns":["api/"]},{"name":"@chi","role":"y","owns":[]}]}`))
	if want := "Started 2 members: an, chi · chi only reads"; err != nil || res.Summary != want {
		t.Errorf("it says %q, want %q (%s, %v)", res.Summary, want, res.Content, err)
	}
}

// A line says what the mail of the lead is about, without the names of its kinds.
func TestTheMailOfTheLeadIsSaidInWords(t *testing.T) {
	t.Parallel()
	for want, mail := range map[string][]team.Message{
		"chi is blocked on task 3: iPhone or Android first?": {{From: "chi", Kind: team.MsgTask, Body: "Task 3 is blocked: iPhone or Android first?"}},
		"chi could not do task 3: no device":                 {{From: "chi", Kind: team.MsgTask, Body: "Task 3 is failed: no device"}},
		"an, binh and chi have nothing to do": {{From: "an", Kind: team.MsgIdle, Body: "an worked on task 1:\ndone"}, {From: "binh", Kind: team.MsgIdle, Body: "binh answered:\nyes"},
			{From: "chi", Kind: team.MsgIdle, Body: "x"}, {From: "an", Kind: team.MsgIdle, Body: "y"}},
		"an asks the lead: which one? · dung tells the lead: a.go:3 leaks · chi has nothing to do": {{From: "chi", Kind: team.MsgIdle, Body: "x"},
			{From: "dung", Kind: team.MsgFinding, Body: "a.go:3 leaks"}, {From: "an", Kind: team.MsgQuestion, Body: "which one?"}},
		"a limit is near: 90% of the money": {{From: "kode", Kind: team.MsgTask, Body: "A limit is near: 90% of the money. There the team is paused in the middle of what it does."}},
	} {
		if got := team.News(mail); got != want {
			t.Errorf("it says %q, want %q", got, want)
		}
	}
}

// In its view a member has its task, and not what it is to call when it is done.
func TestAMemberIsShownWithItsTask(t *testing.T) {
	t.Parallel()
	r := newCrewRig(t, team.Limits{}, dutiful)
	addTask(t, r.store, team.NewTask{Title: "the cart", Description: "Read cart.py and report.", Accept: []string{"every price is seen"}})
	r.spawn("an")
	r.waitLead()
	r.mu.Lock()
	first := r.saved["an"][0].Content
	r.mu.Unlock()
	if !strings.Contains(first, "call task_complete") {
		t.Fatalf("the member is told %q", first)
	}
	if got, want := team.Shown(first), "Task 1: the cart\nRead cart.py and report.\nIt is done when:\n- every price is seen"; got != want {
		t.Errorf("its view begins with %q, want %q", got, want)
	}
}
