package llm

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// After a night with the lid closed the model that the user chose is asked again at once, and not only when
// the computer has been awake for as long as another one was to stand in.
func TestTheFirstModelComesBackByTheClockOnTheWall(t *testing.T) {
	t.Parallel()
	first, second := config.ModelSpec{Provider: "a", Model: "first"}, config.ModelSpec{Provider: "b", Model: "second"}
	tier := config.ModelSpec{Provider: "c", Model: "fast"}
	first.Fallbacks = []string{"second"}
	r := &Router{}
	r.models.Main, r.models.Fast, r.models.Choices = first, tier, []config.ModelSpec{second}
	if !r.FailOver(tier, ErrSilent, false) || !r.FailOver(first, ErrSilent, false) {
		t.Fatal("no other model takes over")
	}
	for name, at := range map[string]bool{"the main model": r.comeBack != r.comeBack.Round(0), "the fast one": r.down[modelKey(tier)] != r.down[modelKey(tier)].Round(0)} {
		if at {
			t.Errorf("%s comes back by the clock that stands still while the computer sleeps", name)
		}
	}
}
