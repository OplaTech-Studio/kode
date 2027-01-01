package slash

import (
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Two conversations with the same words are told apart by when they began.
func TestTheListTellsSessionsWithTheSameTitleApart(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 2, 18, 30, 0, 0, time.Local)
	match := func(title string, began time.Time) memory.SessionMatch {
		return memory.SessionMatch{SessionSummary: memory.SessionSummary{Title: title, CreatedAt: began, UpdatedAt: now}}
	}
	items := sessionItems([]memory.SessionMatch{
		match("the shop is open", now.Add(-25*time.Minute)), match("another", now), match("the shop is open", now.AddDate(0, 0, -40)),
	}, now)
	for i, want := range []string{"begun at 18:05", "", "begun Nov 23 18:30"} {
		if items[i].Note != want {
			t.Errorf("row %d says %q, want %q", i, items[i].Note, want)
		}
	}
}
