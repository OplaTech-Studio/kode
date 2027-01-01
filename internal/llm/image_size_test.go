package llm

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"slices"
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

// moving is a PNG with the chunk that says it is an animation.
func moving(png []byte) []byte {
	const head = 8 + 25                                                                        // the signature and IHDR
	text := slices.Concat([]byte("\x00\x00\x13\x88tEXt"), bytes.Repeat([]byte("k\x00"), 2500)) // of 5000 bytes, before it
	text = binary.BigEndian.AppendUint32(text, crc32.ChecksumIEEE(text[4:]))
	return slices.Concat(png[:head], text, []byte("\x00\x00\x00\x08acTL\x00\x00\x00\x02\x00\x00\x00\x00\xf3\x8d\x93\x70"), png[head:])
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
		{name: "one that moves", in: Image{MediaType: "image/png", Data: moving(pngOf(t, 3000, 300, noise).Data)}, same: true},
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

// A corner of each picture is red when it is seen upright: the one at the top left.
func TestAPhotoIsSentUpright(t *testing.T) {
	t.Parallel()
	const w, h = 1800, 1200 // as it is stored
	corner := map[int][2]int{1: {0, 0}, 2: {w, 0}, 3: {w, h}, 4: {0, h}, 5: {0, 0}, 6: {0, h}, 7: {w, h}, 8: {w, 0}}
	for turn, at := range corner {
		src := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				c := color.RGBA{0xff, 0xff, 0xff, 0xff}
				if x/300 == max(0, at[0]-1)/300 && y/300 == max(0, at[1]-1)/300 {
					c = color.RGBA{0xff, 0, 0, 0xff}
				}
				src.SetRGBA(x, y, c)
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, src, &jpeg.Options{Quality: 100}); err != nil {
			t.Fatal(err)
		}
		// After the start of the file comes what a phone writes there.
		exif := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00" + string(rune(turn)) + "\x00\x00\x00\x00\x00\x00")
		data := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...)
		got, _, err := image.Decode(bytes.NewReader(Image{MediaType: "image/jpeg", Data: append(data, b.Bytes()[2:]...)}.Light().Data))
		if err != nil {
			t.Fatal(err)
		}
		_, green, _, _ := got.At(60, 60).RGBA()
		_, other, _, _ := got.At(got.Bounds().Dx()-60, got.Bounds().Dy()-60).RGBA()
		if upright := got.Bounds().Dx() < got.Bounds().Dy(); green>>8 > 0x40 || other>>8 < 0xc0 || upright != (turn >= 5) {
			t.Errorf("turn %d: %v, green %x at the top left and %x opposite", turn, got.Bounds(), green>>8, other>>8)
		}
	}
	for _, broken := range []string{"", "Exif\x00\x00", "Exif\x00\x00MM\x00*\xff\xff\xff\xff", "Exif\x00\x00II*\x00\x08\x00\x00\x00\xff\xff\x12\x01"} {
		if turn := jpegTurn([]byte(broken)); turn != 1 {
			t.Errorf("%q: turn %d", broken, turn)
		}
	}
}

func TestAPictureThatIsCutOffIsKnown(t *testing.T) {
	t.Parallel()
	whole := pngOf(t, 300, 200, func(x, y int) color.Color { return color.NRGBA{uint8(x), uint8(y), uint8(x * y), 0xff} })
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewGray(image.Rect(0, 0, 30, 20)), nil); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		data []byte
		want bool
	}{
		"whole":                 {whole.Data, false},
		"cut in the middle":     {whole.Data[:len(whole.Data)/2], true},
		"without its last byte": {whole.Data[:len(whole.Data)-1], true},
		"a JPEG without an end": {photo.Bytes()[:photo.Len()-2], false}, // which many programs write
		"no picture":            {[]byte("RIFF....WEBPVP8 "), false},
	} {
		if got := (Image{Data: tc.data}).CutOff(); got != tc.want {
			t.Errorf("%s: cut off = %v", name, got)
		}
	}
}
