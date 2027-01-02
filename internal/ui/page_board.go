package ui

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// PageTeam is how a team stands, for the list of the sessions on another screen.
type PageTeam struct {
	Kind    string `json:"kind"` // Swarm or Teamwork
	Goal    string `json:"goal"`
	Notice  string `json:"notice,omitempty"`
	Done    int    `json:"done"`
	All     int    `json:"all"`
	Blocked int    `json:"blocked,omitempty"`
	StuckBy string `json:"stuckBy,omitempty"` // owner of the single blocked task, if any
	Working int    `json:"working,omitempty"` // agents
	Looks   []int  `json:"looks,omitempty"`   // of some of its agents
	Others  int    `json:"others,omitempty"`  // agents that are not among them
}

// PageCost is what a team or an agent has spent in US dollars, or Unknown when a model has no
// configured price. In JSON it is a number, or the string "unknown".
type PageCost struct {
	USD     float64
	Unknown bool
}

// MarshalJSON encodes a known cost as a JSON number and an unknown or invalid one as "unknown".
func (c PageCost) MarshalJSON() ([]byte, error) {
	if c.Unknown || math.IsNaN(c.USD) || math.IsInf(c.USD, 0) || c.USD < 0 {
		return []byte(`"unknown"`), nil
	}
	return json.Marshal(c.USD)
}

// UnmarshalJSON decodes either a JSON number or the string "unknown".
func (c *PageCost) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte(`"unknown"`)) {
		*c = PageCost{Unknown: true}
		return nil
	}
	var usd float64
	if err := json.Unmarshal(data, &usd); err != nil {
		return err
	}
	*c = PageCost{USD: usd}
	return nil
}

// PageBoard is a TeamBoard for another screen: the same tasks, states and words.
type PageBoard struct {
	PageTeam
	Facts   []string         `json:"facts,omitempty"`
	CostUSD *PageCost        `json:"costUsd,omitempty"`
	Over    bool             `json:"over,omitempty"`
	Tasks   []PageBoardTask  `json:"tasks,omitempty"` // those that are done last, the latest first
	More    int              `json:"more,omitempty"`  // done ones that are not here
	Team    []PageBoardAgent `json:"team,omitempty"`
	Log     []PageBoardEntry `json:"log,omitempty"`
}

// PageBoardTask is a BoardTask. Group is one of the boardGroupNames.
type PageBoardTask struct {
	ID     string           `json:"id"`
	Title  string           `json:"title"`
	Owner  string           `json:"owner,omitempty"`
	Group  string           `json:"group"`
	Note   string           `json:"note,omitempty"`
	Detail string           `json:"detail,omitempty"`
	Stages []PageBoardStage `json:"stages,omitempty"`
	Parts  []PageBoardTask  `json:"parts,omitempty"` // the tasks of a milestone at work
}

// PageBoardStage is how far a milestone is in a stage: done, bad, work or next, and in words.
type PageBoardStage struct {
	State string `json:"state"`
	Says  string `json:"says"`
}

// PageBoardAgent is a BoardMember. Pose names a frame of its axolotl, or the two of one that
// moves, and State is what the board says of it.
type PageBoardAgent struct {
	Name    string    `json:"name"`
	Look    int       `json:"look"`
	Pose    string    `json:"pose"`
	State   string    `json:"state"`
	Rests   bool      `json:"rests,omitempty"` // it waits for something to do
	Usage   string    `json:"usage,omitempty"`
	CostUSD *PageCost `json:"costUsd,omitempty"`
	Detail  string    `json:"detail,omitempty"`
}

// PageBoardEntry is a BoardEntry.
type PageBoardEntry struct {
	At   int64  `json:"at"` // in milliseconds
	From string `json:"from"`
	To   string `json:"to,omitempty"`
	Tag  string `json:"tag,omitempty"`
	Text string `json:"text,omitempty"`
	Bad  bool   `json:"bad,omitempty"`
}

// PageAgent is a sub-agent of a conversation that has no team.
type PageAgent struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
	Does  string `json:"does"`
	Works bool   `json:"works,omitempty"`
	Began int64  `json:"began"` // in milliseconds, as is Took
	Took  int64  `json:"took,omitempty"`
}

var boardGroupNames = [boardGroups]string{BoardWaiting: "waiting", BoardWorking: "working", BoardBlocked: "blocked", BoardDone: "done"}

const (
	pageDoneTasks    = 20 // the latest of them
	pageEntriesEach  = 6  // of the log, for each agent: what its card shows
	pageBoardAgents  = 40
	pageBoardTitle   = 400
	pageBoardText    = 1500
	pageBoardDetails = 100 << 10 // in all; details beyond that are left out
	pageTeamLooks    = 3
)

// PageBoard is b with what its agents do now.
func (a *Activity) PageBoard(b TeamBoard) PageBoard {
	f := boardFrame{teamBoard: &teamBoard{data: b}, st: NewStyles(false)}
	if a != nil {
		f.live = a.agentRows()
	}
	kind, goal, _ := strings.Cut(b.Title, " · ")
	out := PageBoard{PageTeam: PageTeam{Kind: strings.ToUpper(kind[:min(1, len(kind))]) + kind[min(1, len(kind)):], Goal: boardText(goal, pageBoardTitle), Notice: boardText(b.Notice, pageBoardText)}, CostUSD: b.Cost, Over: b.Over}
	for _, fact := range b.Brief {
		out.Facts = append(out.Facts, SingleLineTermSafe(fact))
	}
	f.putTasks(&out)
	f.putTeam(&out)
	each := map[string]int{}
	for _, e := range slices.Backward(b.Log) {
		if e.Good && strings.HasPrefix(e.Tag, "task ") {
			e.Tag += " done" // the terminal has a mark for that
		}
		if each[e.From]++; each[e.From] <= pageEntriesEach && len(out.Log) < pageBoardAgents*pageEntriesEach {
			out.Log = append(out.Log, PageBoardEntry{At: e.At.UnixMilli(), From: boardText(e.From, pageBoardTitle), To: boardText(e.To, pageBoardTitle), Tag: boardText(e.Tag, pageBoardTitle), Text: boardText(cmp.Or(e.Brief, e.Text), pageBoardTitle), Bad: e.Bad})
		}
	}
	slices.Reverse(out.Log)
	return out
}

func boardText(s string, limit int) string {
	return TermSafe(textutil.TruncateUTF8(strings.TrimSpace(s), limit))
}

func (f boardFrame) putTasks(out *PageBoard) {
	room := pageBoardDetails
	var done []BoardTask
	for _, t := range f.data.Tasks {
		if t.Under {
			if n := len(out.Tasks); n > 0 {
				out.Tasks[n-1].addPart(f.pageTask(t, &room))
			}
			continue
		}
		out.All++
		switch t.Group {
		case BoardDone:
			out.Done++
			done = append(done, t)
			continue
		case BoardBlocked:
			out.Blocked++
			if out.Blocked == 1 {
				out.StuckBy = boardText(t.Owner, pageBoardTitle)
			} else {
				out.StuckBy = ""
			}
		}
		out.Tasks = append(out.Tasks, f.pageTask(t, &room))
	}
	slices.Reverse(done)
	slices.SortStableFunc(done, func(x, y BoardTask) int { return y.At.Compare(x.At) })
	out.More = max(0, len(done)-pageDoneTasks)
	for _, t := range done[:len(done)-out.More] {
		out.Tasks = append(out.Tasks, f.pageTask(t, &room))
	}
}

// pageTask is t, with its details as long as there is room for them.
func (f boardFrame) pageTask(t BoardTask, room *int) PageBoardTask {
	out := PageBoardTask{ID: boardText(t.ID, pageBoardTitle), Title: boardText(t.Title, pageBoardTitle), Owner: boardText(t.Owner, pageBoardTitle), Group: boardGroupNames[t.Group], Note: boardText(t.Note, pageBoardTitle)}
	if detail := boardText(t.Detail, pageBoardText); len(detail) <= *room {
		out.Detail = detail
		*room -= len(detail)
	}
	if !begun(t.Cells) {
		return out
	}
	for i, name := range f.data.Stages[:min(len(t.Cells), len(f.data.Stages))] {
		stage := PageBoardStage{State: "work", Says: name + " at work"}
		count, all, counted := strings.Cut(t.Cells[i], "/")
		switch tries, failed := strings.CutPrefix(t.Cells[i], "✗"); {
		case t.Cells[i] == "–":
			continue // it has no such stage
		case t.Cells[i] == "·":
			stage = PageBoardStage{State: "next", Says: name + " to come"}
		case t.Cells[i] == "✓":
			stage = PageBoardStage{State: "done", Says: name + " passed"}
		case failed:
			stage = PageBoardStage{State: "bad", Says: name + " failed" + map[bool]string{true: ", try" + tries}[strings.TrimSpace(tries) != "1"]}
		case counted:
			stage.Says = fmt.Sprintf("%s, %s of %s", name, count, all)
		}
		if out.Note == "" && t.Group != BoardDone && (stage.State == "work" || stage.State == "bad") {
			out.Note = stage.Says
		}
		out.Stages = append(out.Stages, stage)
	}
	return out
}

// addPart puts a task under its milestone, whose card shows who is at it.
func (t *PageBoardTask) addPart(part PageBoardTask) {
	if t.Parts = append(t.Parts, part); t.Owner == "" && part.Group != boardGroupNames[BoardDone] {
		t.Owner = part.Owner
	}
}

func (f boardFrame) putTeam(out *PageBoard) {
	team := slices.Clone(f.data.Team)
	slices.SortStableFunc(team, func(x, y BoardMember) int { return ended(x) - ended(y) })
	for _, m := range team[:min(len(team), pageBoardAgents)] {
		at := f.standing(m)
		if at == atWork {
			out.Working++
			out.putAt(boardText(m.Name, pageBoardTitle))
		}
		switch {
		case at == hasEnded:
		case len(out.Looks) < pageTeamLooks:
			out.Looks = append(out.Looks, m.Look)
		default:
			out.Others++
		}
		out.Team = append(out.Team, PageBoardAgent{
			Name: boardText(m.Name, pageBoardTitle), Look: m.Look, Pose: string(f.mood(m)), State: boardText(f.state(m), pageBoardTitle), Rests: at == isIdle, Usage: boardText(f.usage(m), pageBoardTitle), CostUSD: m.Cost, Detail: boardText(m.Detail, pageBoardText),
		})
	}
}

// putAt puts an agent at work on the card of its milestone, if no task there has one: who plans,
// explores or reviews has the ID of the milestone before its name.
func (b *PageBoard) putAt(name string) {
	for i := range b.Tasks {
		if t := &b.Tasks[i]; t.Owner == "" && t.Group == boardGroupNames[BoardWorking] && strings.HasPrefix(name, strings.ToLower(t.ID)+"-") {
			t.Owner = name
		}
	}
}

func ended(m BoardMember) int {
	if m.State == "ended" {
		return 1
	}
	return 0
}

// Line is how the team stands in a few words.
func (t PageTeam) Line() string {
	if t.All == 0 {
		return t.Kind + " · planning"
	}
	line := fmt.Sprintf("%s · %d of %d done", t.Kind, t.Done, t.All)
	if t.Blocked > 0 {
		line += fmt.Sprintf(", %d blocked", t.Blocked)
	}
	return line
}

// PageAgents are the sub-agents that run and the latest that ended, as the list under the input
// box has them, and how many are at work.
func (a *Activity) PageAgents() (out []PageAgent, atWork int) {
	if a == nil {
		return nil, 0
	}
	for _, r := range a.agentRows() {
		title := strings.TrimSuffix(strings.TrimPrefix(r.title, "Task("), ")")
		one := PageAgent{Name: boardText(r.name, pageBoardTitle), Title: boardText(title, pageBoardTitle), Does: boardText(r.doing, pageBoardTitle), Works: r.running && !r.idle, Began: r.began.UnixMilli()}
		if one.Works {
			atWork++
		} else {
			one.Took = max(1, r.took.Milliseconds())
		}
		out = append(out, one)
	}
	return out, atWork
}

// PageAxolotls are the axolotls for another screen: the frames of the small and large ones, dot by
// dot, the color of each letter in them, and the letters that are others for each look of an agent.
type PageAxolotls struct {
	Ink    map[string]string   `json:"ink"`
	Frames map[string][]string `json:"frames"`
	Large  map[string][]string `json:"large"`
	Looks  []map[string]string `json:"looks"`
}

// AxolotlsForPage draws them from the pack that the terminal shows.
func AxolotlsForPage() (PageAxolotls, error) {
	pack, err := axolotlPack()
	if err != nil {
		return PageAxolotls{}, err
	}
	out := PageAxolotls{Ink: map[string]string{}, Frames: map[string][]string{}, Large: map[string][]string{}}
	for letter, c := range pack.palette {
		out.Ink[string(letter)] = c.hex()
	}
	for name, rows := range pack.loaf {
		out.Frames[name] = trimBlankRows(rows)
	}
	for name, rows := range pack.welcome {
		out.Large[name] = trimBlankRows(rows)
	}
	for _, l := range looks {
		out.Looks = append(out.Looks, map[string]string{"P": l.body.hex(), "G": l.gills.hex(), "D": l.cap.hex(), "E": l.eyes.hex()})
	}
	// A stuck one has no frame of its own in this size, and has the red gills of one that failed.
	out.Frames[string(moodStuck)] = out.Frames[string(moodFailed)]
	return out, nil
}

func (c rgb) hex() string { return fmt.Sprintf("#%02x%02x%02x", c.r, c.g, c.b) }
