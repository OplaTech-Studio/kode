package main

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// While the model writes a long file the screen says so, also after it has said
// something first. It stood still for minutes.
func TestTheScreenSaysThatTheModelWritesALongFile(t *testing.T) {
	t.Parallel()
	var out lockedTestBuf
	renderer := ui.NewRenderer(&out, ui.NewStyles(false))
	s := turnStreams{renderer: renderer, activity: ui.NewActivity(renderer, true, func() int { return 80 })}
	for _, ev := range []llm.StreamEvent{{TextDelta: "I write it now."}, {ToolName: "write_file", ToolBytes: 900}, {ToolName: "write_file", ToolBytes: 5000}} {
		if strings.Contains(out.String(), "Writing") {
			t.Error("a short call is shown")
		}
		if err := s.writeDelta(ev); err != nil {
			t.Fatal(err)
		}
	}
	s.activity.Finish()
	if got := out.String(); !strings.Contains(got, "I write it now.\n") || !strings.Contains(got, "Writing a file… 4 KB") {
		t.Errorf("the screen shows %q", got)
	}
}
