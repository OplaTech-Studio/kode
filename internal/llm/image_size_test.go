package llm

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"testing"
)

func pngOf(t *testing.T, w, h int, at func(x, y int) color.Color) Image {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.Set(x, y, at(x, y))
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return Image{MediaType: "image/png", Data: b.Bytes()}
}

func TestAPictureIsSentLight(t *testing.T) {
	t.Parallel()
	dice := rand.New(rand.NewPCG(1, 2))
	noise := func(_, _ int) color.Color {
		v := dice.Uint32()
		return color.NRGBA{uint8(v >> 24), uint8(v >> 16), uint8(v), 0xff}
	}
	clear := func(x, _ int) color.Color { return color.NRGBA{0xff, 0, 0, uint8(255 * (x % 2))} }
	for _, tc := range []struct {
		name       string
		in         Image
		w, h       int
		same       bool
		wantsMedia string
	}{
		{name: "a photo", in: pngOf(t, 3000, 1000, noise), w: 2048, h: 682, wantsMedia: "image/jpeg"},
		{name: "heavy, not large", in: pngOf(t, 700, 500, noise), w: 700, h: 500, wantsMedia: "image/jpeg"},
		{name: "a drawing", in: pngOf(t, 4096, 40, clear), w: 2048, h: 20, wantsMedia: "image/png"},
		{name: "small", in: pngOf(t, 60, 40, noise), same: true},
		{name: "no picture", in: Image{MediaType: "image/webp", Data: []byte("RIFF....WEBPVP8 ")}, same: true},
		{name: "cut off", in: Image{MediaType: "image/png", Data: pngOf(t, 3000, 10, noise).Data[:60]}, same: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := LightImages([]Image{tc.in})[0]
			if tc.same {
				if !bytes.Equal(got.Data, tc.in.Data) || got.MediaType != tc.in.MediaType {
					t.Fatalf("became %s of %d bytes", got.MediaType, len(got.Data))
				}
				return
			}
			head, format, err := image.DecodeConfig(bytes.NewReader(got.Data))
			if err != nil || head.Width != tc.w || head.Height != tc.h || "image/"+format != got.MediaType || got.MediaType != tc.wantsMedia {
				t.Errorf("%s, %s of %dx%d: %v", got.MediaType, format, head.Width, head.Height, err)
			}
			if len(got.Data) >= len(tc.in.Data) || ImageMediaType(got.Data) != got.MediaType {
				t.Errorf("%d bytes of %d", len(got.Data), len(tc.in.Data))
			}
		})
	}
	// What was clear is white, and thin lines are a mean and not lost.
	small, err := png.Decode(bytes.NewReader(pngOf(t, 4096, 40, clear).Light().Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, a := small.At(100, 10).RGBA(); r>>8 != 0xff || g>>8 != 0x7f || b>>8 != 0x7f || a>>8 != 0xff {
		t.Errorf("half red is %x %x %x %x", r>>8, g>>8, b>>8, a>>8)
	}
}
