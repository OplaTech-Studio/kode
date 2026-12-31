package ui

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
)

// iconGround is what the axolotl of an icon stands on: the dark ground of the page of kode web.
var iconGround = color.RGBA{0x13, 0x16, 0x15, 0xff}

// AppIcon draws kode's axolotl as a square PNG of size pixels. It keeps to the middle, as a
// phone cuts the corners off in a shape of its own. Without ground only its shape shows, in
// white, for the row of small signs at the top of a phone.
func AppIcon(size int, ground bool) ([]byte, error) {
	p, err := axolotlPack()
	if err != nil {
		return nil, err
	}
	rows := p.welcome["idle"]
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	dot := max(1, size*7/10/len(rows[0]))
	if ground {
		draw.Draw(img, img.Bounds(), image.NewUniform(iconGround), image.Point{}, draw.Src)
	} else {
		dot = max(1, size/len(rows[0]))
	}
	left, top := (size-dot*len(rows[0]))/2, (size-dot*len(rows))/2
	for y, row := range rows {
		for x := range len(row) {
			c, ok := p.palette[row[x]]
			if !ok || !ground && row[x] == eyeKey {
				continue
			}
			if !ground {
				c = rgb{0xff, 0xff, 0xff}
			}
			at := image.Rect(left+x*dot, top+y*dot, left+(x+1)*dot, top+(y+1)*dot)
			draw.Draw(img, at, image.NewUniform(color.RGBA{c.r, c.g, c.b, 0xff}), image.Point{}, draw.Src)
		}
	}
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	err = enc.Encode(&out, img)
	return out.Bytes(), err
}
