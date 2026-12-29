package slash

import (
	_ "embed"
	"maps"
	"slices"
)

// guide is how kode works, for its user and for the model that is asked about it.
//
//go:embed guide.md
var guide string

// elsewhere are commands of other agents, with what does the same here.
var elsewhere = map[string]string{
	"usage": "/cost", "stats": "/cost", "status": "/doctor", "sandbox": "/doctor", "review": "/challenge", "security-review": "/challenge",
	"login": "/provider", "logout": "/provider", "new": "/clear", "reset": "/clear", "continue": "/resume", "undo": "/rewind", "checkpoint": "/rewind",
	"settings": "/config", "allowed-tools": "/permissions", "todos": "ctrl+t", "plan": "shift+tab", "summarize": "/compact", "models": "/model",
}

// unknownCommand is the answer to a name that no command has, with the one that was
// probably meant.
func (r *Router) unknownCommand(name string) string {
	hint := "/help lists them"
	if here := elsewhere[name]; here != "" {
		hint = "here it is " + here
	} else if meant := nearest(name, append(slices.Sorted(maps.Keys(r.commands)), "quit")); meant != "" {
		hint = "did you mean /" + meant + "?"
	}
	return "unknown command /" + name + " (" + hint + ")"
}

// nearest is the one of names that is a slip of the finger away from name, or "".
func nearest(name string, names []string) string {
	best, slips := "", 1+min(1, len(name)/5) // two in a longer name
	for _, n := range names {
		if d := typingDistance(name, n); d < slips || d == slips && best == "" {
			best, slips = n, d
		}
	}
	return best
}

// typingDistance counts the letters that are missing, too many, wrong or swapped with
// the next one.
func typingDistance(a, b string) int {
	var before []int
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		next := make([]int, len(b)+1)
		next[0] = i
		for j := 1; j <= len(b); j++ {
			wrong := 1
			if a[i-1] == b[j-1] {
				wrong = 0
			}
			next[j] = min(row[j]+1, next[j-1]+1, row[j-1]+wrong)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				next[j] = min(next[j], before[j-2]+1)
			}
		}
		before, row = row, next
	}
	return row[len(b)]
}
