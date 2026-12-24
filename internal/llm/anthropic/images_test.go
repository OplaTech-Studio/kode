package anthropic_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// One image above a limit would fail every request while it is in the history.
func TestAnImageAboveALimitIsLeftOut(t *testing.T) {
	t.Parallel()
	picture := func(width, height int) llm.Image {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
			t.Fatal(err)
		}
		return llm.Image{MediaType: "image/png", Data: buf.Bytes()}
	}
	small, wide := picture(3000, 1), picture(3001, 1)
	for _, tc := range []struct {
		name   string
		before int // images of earlier turns
		img    llm.Image
		note   string
	}{
		{"the largest", 0, picture(8000, 1), ""},
		{"too wide", 0, picture(8001, 1), "8001x1 pixels and this provider takes 8000"},
		{"too high", 0, picture(1, 8001), "1x8001 pixels"},
		{"too many bytes", 0, llm.Image{MediaType: "image/png", Data: make([]byte, llm.MaxImageBytes+1)}, "5242881 bytes"},
		{"no image kode can measure", 0, llm.Image{MediaType: "image/webp", Data: []byte("RIFF")}, ""},
		{"the last before the stricter limit", 19, wide, ""},
		{"above the stricter limit", 20, wide, "3001x1 pixels and this provider takes 3000"},
		{"within the stricter limit", 20, small, ""},
	} {
		client, sent := answering(t, fixture(t, "text"))
		req := hi(opus)
		for range tc.before {
			req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Images: []llm.Image{small}})
		}
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Content: "look", Images: []llm.Image{tc.img}})
		ask(t, client, req)

		var body struct {
			Messages []struct {
				Content []struct{ Type, Text string }
			}
		}
		if err := json.Unmarshal([]byte((*sent)[0]), &body); err != nil {
			t.Fatal(err)
		}
		content := body.Messages[len(body.Messages)-1].Content
		got := content[len(content)-2] // before the text
		if tc.note == "" && got.Type != "image" || tc.note != "" && (got.Type != "text" || !strings.Contains(got.Text, tc.note)) {
			t.Errorf("%s: %+v, want %q", tc.name, got, tc.note)
		}
	}
}
