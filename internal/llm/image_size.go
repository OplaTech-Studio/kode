package llm

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
)

const (
	// maxImageSide is the longest side a picture is sent with, and maxPhotoSide that of a
	// JPEG, which seldom holds small letters. Models scale larger ones down themselves, or
	// read them in tiles at the price of many thousand tokens.
	maxImageSide = 2048
	maxPhotoSide = 1568
	// lightImageBytes is up to where a picture goes out as it is. Each request carries
	// all pictures again, and some gateways count their bytes as text.
	lightImageBytes = 200 << 10
	// maxImagePixels bounds the memory to scale a picture in.
	maxImagePixels = 64 << 20
	imageQuality   = 80
)

// CutOff reports whether m ends too early, as a screenshot does that is still being written or a
// download that broke. A provider refuses it, "Could not process image", and with it every later
// request of the conversation.
// ponytail: only for a PNG; many programs take a JPEG without its end, and a WebP is not read here
func (m Image) CutOff() bool {
	head, format, err := image.DecodeConfig(bytes.NewReader(m.Data))
	if err != nil || format != "png" || int64(head.Width)*int64(head.Height) > maxImagePixels {
		return false
	}
	_, err = png.Decode(bytes.NewReader(m.Data))
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, png.FormatError("not enough pixel data"))
}

// Light returns m small enough to be sent with every request of a conversation, or m
// itself when nothing is to be gained or the format cannot be read here.
func (m Image) Light() Image {
	head, format, err := image.DecodeConfig(bytes.NewReader(m.Data))
	beforePixels, _, _ := bytes.Cut(m.Data, []byte("IDAT"))
	moves := format == "gif" || format == "png" && bytes.Contains(beforePixels, []byte("acTL"))
	if err != nil || moves || int64(head.Width)*int64(head.Height) > maxImagePixels {
		return m
	}
	side, most := max(head.Width, head.Height), maxImageSide
	if format == "jpeg" {
		most = maxPhotoSide
	}
	if side <= most && len(m.Data) <= lightImageBytes {
		return m
	}
	src, _, err := image.Decode(bytes.NewReader(m.Data))
	if err != nil {
		return m
	}
	if turn := jpegTurn(m.Data); format == "jpeg" && turn != 1 {
		src = turned{src, turn}
	}
	small := onWhite(src, max(1, float64(side)/float64(most)))
	best := m
	keep := func(mediaType string, data *bytes.Buffer, err error) {
		if err == nil && data.Len() > 0 && data.Len() < len(best.Data) {
			best = Image{MediaType: mediaType, Data: data.Bytes()}
		}
	}
	var asJPEG, asPNG bytes.Buffer
	keep("image/jpeg", &asJPEG, jpeg.Encode(&asJPEG, small, &jpeg.Options{Quality: imageQuality}))
	keep("image/png", &asPNG, png.Encode(&asPNG, small)) // drawings and text
	return best
}

// LightImages are images as Light returns them.
func LightImages(images []Image) []Image {
	light := make([]Image, len(images))
	for i, m := range images {
		light[i] = m.Light()
	}
	return light
}

// onWhite is src on a white ground, scale times smaller. Each point is the mean of the
// points of src that it stands for, so that thin lines and letters stay.
func onWhite(src image.Image, scale float64) *image.RGBA {
	b := src.Bounds()
	w, h := max(1, int(float64(b.Dx())/scale)), max(1, int(float64(b.Dy())/scale))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0 := b.Min.Y + y*b.Dy()/h
		y1 := max(y0+1, b.Min.Y+(y+1)*b.Dy()/h)
		for x := range w {
			x0 := b.Min.X + x*b.Dx()/w
			x1 := max(x0+1, b.Min.X+(x+1)*b.Dx()/w)
			var red, green, blue, alpha, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, bl, a := src.At(sx, sy).RGBA()
					red, green, blue, alpha, n = red+uint64(r), green+uint64(g), blue+uint64(bl), alpha+uint64(a), n+1
				}
			}
			ground := 0xffff*n - alpha
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((red + ground) / n >> 8), G: uint8((green + ground) / n >> 8), B: uint8((blue + ground) / n >> 8), A: 0xff,
			})
		}
	}
	return dst
}
