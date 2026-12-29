package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestAPictureIsWrittenLikeAnyFile(t *testing.T) {
	t.Parallel()
	const png = "\x89PNG\r\n\x1a\n"
	approver := &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
		if req.NewContent != "(a picture of 1 KB)" {
			t.Errorf("the user is shown %q", req.NewContent)
		}
		return ui.ApprovalResult{Feedback: "not there"}, nil
	}}
	for _, tc := range []struct {
		name, mode, path, before, want string
		written                        bool
	}{
		{"a new one", "auto", "docs/shots/home.png", "", "saved as docs/shots/home.png", true},
		{"instead of another", "auto", "home.png", png + "old", "saved as home.png", true},
		{"instead of a text", "auto", "home.png", "a text", "which is no picture", false},
		{"with another name", "auto", "home.go", "", "has to end in .png", false},
		{"outside", "auto", "../home.png", "", "outside the project", false},
		{"in plan mode", "plan", "home.png", "", "plan", false},
		{"when the user says no", "default", "home.png", "", "not there", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, ctx := newBackgroundTestRegistry(t, tc.mode, 0, nil, approver)
			file := filepath.Join(env.ws.WorktreeRoot, filepath.FromSlash(tc.path))
			if tc.before != "" {
				if err := os.WriteFile(file, []byte(tc.before), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := reg.SavePicture(ctx, "browser_screenshot", tc.path, []byte(png+"new"))
			if err != nil || out.IsError == tc.written || !strings.Contains(out.Content, tc.want) {
				t.Errorf("got %q, %v", out.Content, err)
			}
			if got, _ := os.ReadFile(file); (string(got) == png+"new") != tc.written {
				t.Errorf("the file holds %q", got)
			}
		})
	}
}
