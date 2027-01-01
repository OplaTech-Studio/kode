package main

import (
	"strings"
	"testing"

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
