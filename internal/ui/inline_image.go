package ui

import (
	"bytes"
	"container/list"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif" // registers the GIF decoder; the first frame is drawn
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"strings"
	"syscall"
)

// ImageProtocol is the terminal's inline image protocol.
type ImageProtocol uint8

const (
	ImageNone   ImageProtocol = iota
	ImageKitty                // kitty graphics protocol (kitty, Ghostty, WezTerm)
	ImageITerm2               // iTerm2 inline images
)

const (
	maxImageFileBytes = 5 << 20
	// maxImageBytesPerStream bounds the image data one answer, or one /resume
	// transcript, may draw; later images print as their [image: alt] line.
	maxImageBytesPerStream = 20 << 20
	// maxImageCacheBytes and maxImageCacheEntries bound the images a
	// renderer keeps; the least recently drawn go first.
	maxImageCacheBytes   = 32 << 20
	maxImageCacheEntries = 256
	// An image is drawn at most maxImageCols x maxImageRows cells, which on
	// a HiDPI terminal (16 x 32 pixel cells) is 960 x 640 pixels; a bigger
	// one is scaled down to fit maxImageWidthPx x maxImageHeightPx first.
	maxImageWidthPx  = 800
	maxImageHeightPx = 640
	// maxImagePixels bounds decoding, so a small file cannot expand into a
	// huge bitmap.
	maxImagePixels = 16 << 20
	maxImageCols   = 60
	maxImageRows   = 20
	kittyChunkSize = 4096
)

// imageData is a local image ready to draw: its pixel size and the bytes
// sent to the terminal (PNG, or for iTerm2 the file itself when it needs no
// scaling). ok is false for a file that cannot be drawn.
type imageData struct {
	ok   bool
	w, h int
	data []byte
}

// inlineImage is a local image found in a line, drawn below it.
type inlineImage struct {
	alt, ref string
	data     *imageData
}

func imageLabel(alt string) string {
	if strings.TrimSpace(alt) == "" {
		return "[image]"
	}
	return "[image: " + alt + "]"
}

// image returns the drawable image a Markdown image reference names, or nil.
// Only a path the resolver places in the workspace is read, once while it
// stays cached; URLs are never fetched. Reading, decoding and scaling run
// without the lock, so other streams keep rendering meanwhile.
func (lk *linker) image(ref string) *imageData {
	if !lk.imagesOn() {
		return nil
	}
	abs, ok := lk.resolveRef(ref)
	if !ok {
		return nil
	}
	d := lk.cachedImage(abs)
	if d == nil {
		d = lk.cacheImage(abs, lk.load(abs))
	}
	if !d.ok {
		return nil
	}
	return d
}

// cachedImage returns the cached image for abs, now the most recent, or nil.
func (lk *linker) cachedImage(abs string) *imageData {
	lk.mu.Lock()
	defer lk.mu.Unlock()
	if el, ok := lk.imgs[abs]; ok {
		lk.imgLRU.MoveToFront(el)
		return el.Value.(*cachedImage).data
	}
	return nil
}

type cachedImage struct {
	abs  string
	data *imageData
}

// cacheImage keeps d for abs, evicting the least recently used images over
// the cache bounds, and returns the image to use: d, or the one another
// stream cached meanwhile.
func (lk *linker) cacheImage(abs string, d *imageData) *imageData {
	lk.mu.Lock()
	defer lk.mu.Unlock()
	if el, ok := lk.imgs[abs]; ok {
		lk.imgLRU.MoveToFront(el)
		return el.Value.(*cachedImage).data
	}
	if lk.imgs == nil {
		lk.imgs = make(map[string]*list.Element)
	}
	lk.imgs[abs] = lk.imgLRU.PushFront(&cachedImage{abs: abs, data: d})
	lk.imgsBytes += len(d.data)
	for lk.imgLRU.Len() > 1 && (lk.imgsBytes > maxImageCacheBytes || lk.imgLRU.Len() > maxImageCacheEntries) {
		old := lk.imgLRU.Remove(lk.imgLRU.Back()).(*cachedImage)
		delete(lk.imgs, old.abs)
		lk.imgsBytes -= len(old.data.data)
	}
	return d
}

// loadImage reads the image in a regular file of at most maxImageFileBytes.
func loadImage(abs string, proto ImageProtocol, maxW, maxH int) *imageData {
	bad := &imageData{}
	if st, err := os.Lstat(abs); err != nil || !st.Mode().IsRegular() || st.Size() > maxImageFileBytes {
		return bad
	}
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return bad
	}
	defer func() { _ = f.Close() }()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return bad
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxImageFileBytes+1))
	if err != nil || len(raw) > maxImageFileBytes {
		return bad
	}
	return drawable(raw, proto, maxW, maxH)
}

// drawable is the image in raw, a PNG, JPEG or GIF by its magic bytes. One larger
// than it can be drawn is scaled down and sent as PNG; kitty takes only PNG, so
// other formats are re-encoded for it.
func drawable(raw []byte, proto ImageProtocol, maxW, maxH int) *imageData {
	bad := &imageData{}
	format := sniffImage(raw)
	if format == "" {
		return bad
	}
	cfg, got, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || got != format || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxImagePixels {
		return bad
	}
	w, h := fitPixels(cfg.Width, cfg.Height, maxW, maxH)
	scale := w != cfg.Width || h != cfg.Height
	if !scale && (format == "png" || proto == ImageITerm2) {
		return &imageData{ok: true, w: w, h: h, data: raw}
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return bad
	}
	if scale {
		img = downscale(img, w, h)
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil || buf.Len() > maxImageBytesPerStream {
		return bad
	}
	return &imageData{ok: true, w: w, h: h, data: buf.Bytes()}
}

// fitPixels is the size of a w x h image scaled down, keeping its aspect
// ratio, to fit maxW x maxH; a smaller image keeps its size.
func fitPixels(w, h, maxW, maxH int) (int, int) {
	if w <= maxW && h <= maxH {
		return w, h
	}
	f := min(float64(maxW)/float64(w), float64(maxH)/float64(h))
	return max(1, int(float64(w)*f)), max(1, int(float64(h)*f))
}

// downscale shrinks src to w x h by averaging the source pixels under each
// target pixel. The source is converted a strip of rows at a time, so a large
// image never needs a second full-size copy.
func downscale(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	strip := image.NewRGBA(image.Rect(0, 0, sw, sh/h+1))
	for y := range h {
		y0, y1 := y*sh/h, max(y*sh/h+1, (y+1)*sh/h)
		rows := image.Rect(0, 0, sw, y1-y0)
		draw.Draw(strip, rows, src, image.Pt(b.Min.X, b.Min.Y+y0), draw.Src)
		for x := range w {
			x0, x1 := x*sw/w, max(x*sw/w+1, (x+1)*sw/w)
			var sum [4]uint64
			for sy := range y1 - y0 {
				px := strip.Pix[sy*strip.Stride+4*x0 : sy*strip.Stride+4*x1]
				for i := 0; i < len(px); i += 4 {
					sum[0] += uint64(px[i])
					sum[1] += uint64(px[i+1])
					sum[2] += uint64(px[i+2])
					sum[3] += uint64(px[i+3])
				}
			}
			n := uint64((x1 - x0) * (y1 - y0))
			o := y*dst.Stride + 4*x
			for c := range 4 {
				dst.Pix[o+c] = uint8(sum[c] / n)
			}
		}
	}
	return dst
}

// sniffImage names the image format by magic bytes: png, jpeg or gif, or ""
// for anything else (WebP has no standard library decoder).
func sniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "gif"
	}
	return ""
}

// imageCells fits a w x h pixel image in at most maxCols columns and maxRows
// rows, keeping its aspect ratio for cells twice as tall as they are wide.
// An image is not enlarged past one column per 8 pixels.
func imageCells(w, h, maxCols, maxRows int) (cols, rows int) {
	maxCols, maxRows = max(1, maxCols), max(1, maxRows)
	cols = min(maxCols, max(1, (w+7)/8))
	rows = max(1, int(math.Round(float64(cols)*float64(h)/float64(w)/2)))
	if rows > maxRows {
		rows = maxRows
		cols = min(maxCols, max(1, int(math.Round(float64(rows)*2*float64(w)/float64(h)))))
	}
	return cols, rows
}

// kittyImage is the kitty graphics command that shows a PNG over cols x rows
// cells: base64 chunks of at most 4096 bytes, m=1 on all but the last. Only
// the first chunk carries the keys, more of them included; q=2 keeps the terminal
// from replying. The cursor ends on the image's last row, right of it.
func kittyImage(pngData []byte, more string, cols, rows int) string {
	enc := base64.StdEncoding.EncodeToString(pngData)
	var b strings.Builder
	for first := true; first || enc != ""; first = false {
		n := min(len(enc), kittyChunkSize)
		chunk := enc[:n]
		enc = enc[n:]
		b.WriteString("\x1b_G")
		if first {
			fmt.Fprintf(&b, "a=T,%sf=100,c=%d,r=%d,q=2,", more, cols, rows)
		}
		if enc != "" {
			b.WriteString("m=1;")
		} else {
			b.WriteString("m=0;")
		}
		b.WriteString(chunk)
		b.WriteString("\x1b\\")
	}
	return b.String()
}

// iterm2Image is the iTerm2 inline image escape for a file's bytes.
func iterm2Image(data []byte, cols, rows int) string {
	return fmt.Sprintf("\x1b]1337;File=inline=1;size=%d;width=%d;height=%d;preserveAspectRatio=1:%s\a",
		len(data), cols, rows, base64.StdEncoding.EncodeToString(data))
}

// load reads the image at abs in the size that it is drawn in at the moment.
func (lk *linker) load(abs string) *imageData {
	if lk.fullscreen.Load() {
		return loadImage(abs, lk.images, maxCellImageWidthPx, maxCellImageHeightPx)
	}
	return loadImage(abs, lk.images, maxImageWidthPx, maxImageHeightPx)
}

// draw returns the lines that show d in at most width columns, and how many rows of the
// terminal it takes below them.
func (lk *linker) draw(d *imageData, width int) (lines []string, below int) {
	if lk.fullscreen.Load() {
		cols, rows := imageCells(d.w, d.h, min(width, maxCellImageCols), maxCellImageRows)
		return kittyCells(d.data, cols, rows), 0
	}
	cols, rows := imageCells(d.w, d.h, min(width, maxImageCols), maxImageRows)
	if lk.images == ImageKitty {
		return []string{kittyImage(d.data, "", cols, rows)}, rows - 1
	}
	return []string{iterm2Image(d.data, cols, rows)}, rows - 1
}

// drawImages draws the local images of the line just printed, each on its
// own rows with a dim caption, or as its [image: alt] line once the stream's
// image budget is spent.
func (m *markdownStream) drawImages() error {
	imgs := m.pendingImgs
	m.pendingImgs = nil
	for _, im := range imgs {
		if err := m.drawImage(im); err != nil {
			return err
		}
	}
	return nil
}

func (m *markdownStream) drawImage(im inlineImage) error {
	target := ""
	if m.links.linksOn() {
		target, _ = m.links.fileURL(im.ref)
	}
	style := spanBold
	if target != "" {
		style = spanUnderline | spanAccent
	}
	d := im.data
	if *m.imgBudget < len(d.data) {
		return m.emitWrappedSpans([]styledSpan{{text: imageLabel(im.alt), style: style, link: target}}, "", 0, "", 0)
	}
	*m.imgBudget -= len(d.data)
	lines, below := m.links.draw(d, m.graphicWidth())
	for _, line := range lines {
		if err := m.emitPrefixed(line); err != nil {
			return err
		}
	}
	if m.onImageRows != nil {
		m.onImageRows(below)
	}
	caption := im.alt
	if strings.TrimSpace(caption) == "" {
		caption = im.ref
	}
	return m.emitWrappedSpans([]styledSpan{{text: caption, style: spanDim, link: target}}, "", 0, "", 0)
}

// ImageFile draws the local image at abs inline, with name as a dim caption,
// when the terminal shows images here; it reports whether it drew it. abs is a file kode itself keeps (an artifact), not a path
// from the model.
func (r *Renderer) ImageFile(abs, name string) bool {
	if !r.links.imagesOn() {
		return false
	}
	d := r.links.load(abs)
	if !d.ok {
		return false
	}
	width := defaultTermWidth
	if r.widthFn != nil {
		if w := r.widthFn(); w > 0 {
			width = w
		}
	}
	lines, below := r.links.draw(d, width-4)
	_, _ = io.WriteString(r.out, "  "+strings.Join(lines, "\n  ")+"\n  "+r.styles.Dim(oneLine(name))+"\n")
	r.rows.add(below)
	return true
}
