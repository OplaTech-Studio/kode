package main

import (
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A conversation that is compacted right after the user has sent a message, which takes
// minutes, must not look as if it hung: no step has begun then.
func TestTheScreenSaysThatItCompactsAtTheStartOfATurn(t *testing.T) {
	t.Parallel()
	var screen lockedTestBuf
	activity := ui.NewActivity(ui.NewRenderer(&screen, ui.NewStyles(false)), true, func() int { return 80 })
	defer activity.Finish()
	activityHooks(activity, nil).OnCompacting()
	waitForOutput(t, &screen, strings.TrimSuffix(compactingLine, "…"))
}

// Nor must a turn that waits by itself look as if the model thought.
func TestTheScreenSaysWhyATurnWaits(t *testing.T) {
	t.Parallel()
	var screen lockedTestBuf
	activity := ui.NewActivity(ui.NewRenderer(&screen, ui.NewStyles(false)), true, func() int { return 100 })
	defer activity.Finish()
	activityHooks(activity, nil).OnPause(32*time.Second, 17)
	waitForOutput(t, &screen, "17 steps brought nothing new; the next one comes in 32s · ctrl+c to stop")
}
