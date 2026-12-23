package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrintAttachesImages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	png, text := filepath.Join(dir, "shot one.png"), filepath.Join(dir, "notes.png")
	for path, data := range map[string][]byte{png: pngHeader, text: []byte("not an image")} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const vision = "    vision: true\n" // continues models.main
	for _, tc := range []struct {
		name, config string
		args         []string
		want         string // the error, or "" for an answer
	}{
		{"two images", vision, []string{"--image", png, "--image", png}, ""},
		{"a model without vision", "", []string{"--image", png}, "does not accept images"},
		{"not an image", vision, []string{"--image", text}, "want a PNG, JPEG, GIF or WebP file of at most 5 MiB"},
		{"no such file", vision, []string{"--image", filepath.Join(dir, "gone.png")}, "gone.png"},
		{"too many", vision, []string{"--image", png, "--image", png, "--image", png, "--image", png, "--image", png}, "at most 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runPrint(t, tc.config, strings.NewReader(""), answerDone, append(tc.args, "-p", "what is this?")...)
			if tc.want != "" {
				if run.err == nil || !strings.Contains(run.err.Error(), tc.want) || len(run.requests) > 0 {
					t.Errorf("%d requests, error %v, want %q before any", len(run.requests), run.err, tc.want)
				}
				return
			}
			if run.err != nil {
				t.Fatal(run.err)
			}
			body := string(run.requests[0]["messages"])
			if n := strings.Count(body, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pngHeader)); n != 2 {
				t.Errorf("%d images in the request, want 2: %s", n, body)
			}
			if !strings.Contains(body, `what is this?\n[Image #1]\n[Image #2]`) {
				t.Errorf("the prompt does not name its images: %s", body)
			}
		})
	}
	if _, err := parseFlags([]string{"--image", png, "explain"}); err == nil {
		t.Error("--image without -p was accepted")
	}
}
