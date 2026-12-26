package main

import (
	"strings"
	"testing"
)

func TestACommandOfKodeIsNotSentToTheModel(t *testing.T) {
	t.Parallel()
	for prompt, refused := range map[string]bool{
		"/cost": true, "/exit": true, "/Model x": true,
		"/usr/bin/foo fails, why?": false, "/nothing-of-that-name": false, "what does /cost do?": false,
	} {
		got, _, _, err := expandLeadingSlash(t.Context(), nil, nil, t.TempDir(), prompt)
		if refused && (err == nil || !strings.Contains(err.Error(), "in an interactive session only")) {
			t.Errorf("%s: %v", prompt, err)
		}
		if !refused && (err != nil || got != prompt) {
			t.Errorf("%s: becomes %q, %v", prompt, got, err)
		}
	}
	got, _, matched, err := expandLeadingSlash(t.Context(), nil, nil, t.TempDir(), "/challenge the commits since main")
	if err != nil || !matched || !strings.Contains(got, "The changes: the commits since main\n") {
		t.Errorf("/challenge becomes %q, %v", got, err)
	}
}
