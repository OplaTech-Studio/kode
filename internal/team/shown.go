package team

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What a person reads of a team. What its agents are told is in tools.go and crew.go: that names
// tools and says what to do next, which is nothing to read for anybody else.

// maxSaid is how much of the words of an agent stands in a line about them.
const maxSaid = 200

// said is what came of a call that worked, in words for a person; text is what the agent reads.
func (d desk) said(ctx context.Context, tool string, args json.RawMessage, text string) string {
	paused := ""
	if d.crew.Paused() {
		paused = " · the team is paused"
	}
	switch tool {
	case "team_spawn":
		return saidStarted(args) + paused
	case "task_create":
		var a createArgs
		_ = json.Unmarshal(args, &a) // it has run with them
		return fmt.Sprintf("Added %d %s", len(a.Tasks), textutil.Plural(len(a.Tasks), "task", "tasks")) + paused
	case "task_update":
		return saidChanged(args)
	case "task_complete":
		_, files, _ := strings.Cut(text, "; handed in ")
		return strings.TrimSuffix(fmt.Sprintf("Task %d is done · handed in: %s", idOf(args), files), " · handed in: ")
	case "task_claim", "task_get":
		t, err := d.crew.task(ctx, idOf(args))
		if err != nil {
			return ""
		}
		return fmt.Sprintf("%s · %s", t.Title, t.State.shown())
	case "task_list", "team_status":
		return d.crew.standing(ctx)
	case "team_message":
		return "Sent"
	case "team_shutdown":
		if strings.HasPrefix(text, allEnded) {
			return "Every member has ended; the team is still there"
		}
	}
	return ui.ClipOneLine(strings.ToUpper(text[:min(1, len(text))])+text[min(1, len(text)):], 120)
}

func idOf(args json.RawMessage) int {
	var a taskArgs
	_ = json.Unmarshal(args, &a)
	return a.ID
}

// saidStarted names the members that were started, and those that change nothing.
func saidStarted(args json.RawMessage) string {
	var a spawnArgs
	_ = json.Unmarshal(args, &a)
	var names, readers []string
	for _, m := range a.Members {
		name := strings.TrimPrefix(m.Name, "@")
		if names = append(names, name); !m.Runs && (m.Owns == nil || len(given(*m.Owns)) == 0) {
			readers = append(readers, name)
		}
	}
	out := fmt.Sprintf("Started %d %s: %s", len(names), textutil.Plural(len(names), "member", "members"), strings.Join(names, ", "))
	switch {
	case len(readers) == 0:
		return out
	case len(names) == 1:
		return out + " · it only reads"
	case len(readers) == len(names):
		return out + " · they only read"
	}
	return out + " · " + andJoined(readers) + " only " + textutil.Plural(len(readers), "reads", "read")
}

// saidChanged is what an agent has said of a task or done with it.
func saidChanged(args json.RawMessage) string {
	var a manageArgs
	_ = json.Unmarshal(args, &a)
	change, _ := a.change() // as it was made
	note := ui.ClipOneLine(change.Note, maxSaid)
	switch {
	case change.State == "" && change.Free:
		return fmt.Sprintf("Task %d is free for anybody", a.ID)
	case change.State == "" && change.Owner != "":
		return fmt.Sprintf("Task %d is for %s now", a.ID, change.Owner)
	case change.State == "", change.State == TaskInProgress:
		return strings.TrimSuffix(fmt.Sprintf("Task %d goes on: %s", a.ID, note), ": ")
	}
	return strings.TrimSuffix(fmt.Sprintf("Task %d is %s: %s", a.ID, change.State.shown(), note), ": ")
}

// shown is how a task stands, in the words of the board.
func (s TaskState) shown() string {
	switch s {
	case TaskPending, TaskReady:
		return "waiting"
	case TaskClaimed, TaskInProgress:
		return "at work"
	case TaskCompleted:
		return "done"
	}
	return string(s)
}

// standing is how the team stands in a line.
func (c *Crew) standing(ctx context.Context) string {
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	if err != nil {
		return ""
	}
	done := len(slices.DeleteFunc(slices.Clone(tasks), func(t Task) bool { return t.State != TaskCompleted }))
	return fmt.Sprintf("%d %s, %d done · %d of %d members at work", len(tasks), textutil.Plural(len(tasks), "task", "tasks"), done, c.Working(), c.Size())
}

func andJoined(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

var aboutTask = regexp.MustCompile(`^Task (\d+) is (blocked|failed): `)

// News says what mail for the lead is about. What an agent asks or cannot do comes first.
func News(mail []Message) string {
	var wants, says, free []string
	for _, m := range mail {
		body := ui.ClipOneLine(m.Body, maxSaid)
		about := aboutTask.FindStringSubmatch(body)
		switch {
		case m.Kind == MsgIdle:
			if !slices.Contains(free, m.From) {
				free = append(free, m.From)
			}
		case m.Kind == MsgTask && about != nil:
			how := map[string]string{"blocked": "is blocked on", "failed": "could not do"}[about[2]]
			wants = append(wants, strings.TrimSuffix(fmt.Sprintf("%s %s task %s: %s", m.From, how, about[1], body[len(about[0]):]), ": "))
		case strings.HasPrefix(body, teamPaused): // which has been said, and why
			wants = append(wants, "the lead says how far the team got")
		case m.Kind == MsgTask: // from kode: how it is comes first, and then what the lead is to do
			first, _, _ := strings.Cut(body, ". ")
			wants = append(wants, strings.ToLower(first[:min(1, len(first))])+first[min(1, len(first)):])
		case m.Kind == MsgQuestion:
			wants = append(wants, m.From+" asks the lead: "+body)
		default:
			says = append(says, m.From+" tells the lead: "+body)
		}
	}
	if len(free) > 0 {
		says = append(says, andJoined(free)+" "+textutil.Plural(len(free), "has", "have")+" nothing to do")
	}
	return strings.Join(append(wants, says...), " · ")
}

var (
	typedLetter = regexp.MustCompile(`<` + letterTag + `>\nMessage \d+ from ` + User + ` \([a-z_]+\)\. [^\n]*\n</` + letterTag + `>\n`)
	otherLetter = regexp.MustCompile(`(?s)<` + letterTag + `>\nMessage \d+ from (\S+) \(([a-z_]+)\)\. [^\n]*\n\n(.*?)\n</` + letterTag + `>`)
	givenTask   = regexp.MustCompile(`(?m)^Task (\d+) of the team's board is yours: `)
	openTask    = regexp.MustCompile(`(?m)^(Task \d+ is still in progress)\. Finish it and .*$`)
)

// Shown is a text for a member as the user sees it in the view of the member: its task, what they
// typed themselves, and who says the rest.
func Shown(text string) string {
	text = typedLetter.ReplaceAllString(text, "")
	text = strings.ReplaceAll(otherLetter.ReplaceAllString(text, "$1 ($2): $3"), " ("+string(MsgText)+"): ", ": ")
	text = openTask.ReplaceAllString(givenTask.ReplaceAllString(text, "Task $1: "), "$1")
	return strings.ReplaceAll(text, taskEnd, "")
}
