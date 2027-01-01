package ui

import (
	"context"
	"io"
	"strings"
	"testing"
)

// What happens in the apps of the user is never decided by the second model.
func TestStepsInAnAppAreNotJudged(t *testing.T) {
	t.Parallel()
	judged := false
	p := NewPrompter(PrompterOptions{In: strings.NewReader(""), Out: io.Discard, Judge: func(context.Context, Request) (ApprovalResult, bool) {
		judged = true
		return ApprovalResult{Approved: true}, true
	}})
	steps, err := p.ApproveAppSteps(t.Context(), AppStepsPrompt{App: "Lists", Window: "Today", Steps: []string{`press button "Pay"`}})
	app, appErr := p.ApproveApp(t.Context(), AppPrompt{App: "Lists", ID: "app.list"})
	if judged || steps.Approved || app.Approved {
		t.Errorf("judged = %v, steps = %+v (%v), app = %+v (%v)", judged, steps, err, app, appErr)
	}
}
