package ui

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// In fullscreen kode draws every row itself and scrolls them, so an image cannot lie
// over the screen as in classic mode. With kitty's Unicode placeholders it is text: the
// terminal gets the image once, and shows the part of it that a cell names. The cell is
// imageCell with two marks, for its row and its column, in a color that is the number of
// the image.
const (
	imageCell = "\U0010EEEE"
	// Those cells make room for a picture that one can read, as the view scrolls.
	maxCellImageCols     = 200
	maxCellImageRows     = 45
	maxCellImageWidthPx  = 2400
	maxCellImageHeightPx = 1600
)

// cellMarks are kitty's marks for the numbers from 0 (rowcolumn-diacritics.txt).
var cellMarks = []rune("\u0305\u030D\u030E\u0310\u0312\u033D\u033E\u033F\u0346\u034A\u034B\u034C" +
	"\u0350\u0351\u0352\u0357\u035B\u0363\u0364\u0365\u0366\u0367\u0368\u0369" +
	"\u036A\u036B\u036C\u036D\u036E\u036F\u0483\u0484\u0485\u0486\u0487\u0592" +
	"\u0593\u0594\u0595\u0597\u0598\u0599\u059C\u059D\u059E\u059F\u05A0\u05A1" +
	"\u05A8\u05A9\u05AB\u05AC\u05AF\u05C4\u0610\u0611\u0612\u0613\u0614\u0615" +
	"\u0616\u0617\u0657\u0658\u0659\u065A\u065B\u065D\u065E\u06D6\u06D7\u06D8" +
	"\u06D9\u06DA\u06DB\u06DC\u06DF\u06E0\u06E1\u06E2\u06E4\u06E7\u06E8\u06EB" +
	"\u06EC\u0730\u0732\u0733\u0735\u0736\u073A\u073D\u073F\u0740\u0741\u0743" +
	"\u0745\u0747\u0749\u074A\u07EB\u07EC\u07ED\u07EE\u07EF\u07F0\u07F1\u07F3" +
	"\u0816\u0817\u0818\u0819\u081B\u081C\u081D\u081E\u081F\u0820\u0821\u0822" +
	"\u0823\u0825\u0826\u0827\u0829\u082A\u082B\u082C\u082D\u0951\u0953\u0954" +
	"\u0F82\u0F83\u0F86\u0F87\u135D\u135E\u135F\u17DD\u193A\u1A17\u1A75\u1A76" +
	"\u1A77\u1A78\u1A79\u1A7A\u1A7B\u1A7C\u1B6B\u1B6D\u1B6E\u1B6F\u1B70\u1B71" +
	"\u1B72\u1B73\u1CD0\u1CD1\u1CD2\u1CDA\u1CDB\u1CE0\u1DC0\u1DC1\u1DC3\u1DC4" +
	"\u1DC5\u1DC6\u1DC7\u1DC8\u1DC9\u1DCB\u1DCC\u1DD1\u1DD2\u1DD3\u1DD4\u1DD5" +
	"\u1DD6\u1DD7\u1DD8\u1DD9\u1DDA\u1DDB\u1DDC\u1DDD\u1DDE\u1DDF\u1DE0\u1DE1" +
	"\u1DE2\u1DE3\u1DE4\u1DE5\u1DE6\u1DFE\u20D0\u20D1\u20D4\u20D5\u20D6\u20D7" +
	"\u20DB\u20DC\u20E1\u20E7\u20E9\u20F0\u2CEF\u2CF0\u2CF1\u2DE0\u2DE1\u2DE2" +
	"\u2DE3\u2DE4\u2DE5\u2DE6\u2DE7\u2DE8\u2DE9\u2DEA\u2DEB\u2DEC\u2DED\u2DEE" +
	"\u2DEF\u2DF0\u2DF1\u2DF2\u2DF3\u2DF4\u2DF5\u2DF6\u2DF7\u2DF8\u2DF9\u2DFA" +
	"\u2DFB\u2DFC\u2DFD\u2DFE\u2DFF\uA66F\uA67C\uA67D\uA6F0\uA6F1\uA8E0\uA8E1" +
	"\uA8E2\uA8E3\uA8E4\uA8E5\uA8E6\uA8E7\uA8E8\uA8E9\uA8EA\uA8EB\uA8EC\uA8ED" +
	"\uA8EE\uA8EF\uA8F0\uA8F1\uAAB0\uAAB2\uAAB3\uAAB7\uAAB8\uAABE\uAABF\uAAC1" +
	"\uFE20\uFE21\uFE22\uFE23\uFE24\uFE25\uFE26\U00010A0F\U00010A38\U0001D185\U0001D186\U0001D187" +
	"\U0001D188\U0001D189\U0001D1AA\U0001D1AB\U0001D1AC\U0001D1AD\U0001D242\U0001D243\U0001D244")

// kittyCells are the rows that show a PNG over cols x rows cells. The first begins with
// the image itself. Its number comes from what it is, so that a Screen knows one that it
// has sent before.
func kittyCells(pngData []byte, cols, rows int) []string {
	return numberedCells(imageNumber(pngData, cols, rows), pngData, cols, rows)
}

func numberedCells(id uint32, pngData []byte, cols, rows int) []string {
	cols, rows = min(cols, len(cellMarks)), min(rows, len(cellMarks))
	out := make([]string, rows)
	for r := range out {
		var b strings.Builder
		if r == 0 {
			b.WriteString(kittyImage(pngData, fmt.Sprintf("U=1,i=%d,", id), cols, rows))
		}
		fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm", id>>16, id>>8&0xff, id&0xff)
		for c := range cols {
			b.WriteString(imageCell + string(cellMarks[r]) + string(cellMarks[c]))
		}
		out[r] = b.String() + sgrReset
	}
	return out
}

func imageNumber(pngData []byte, cols, rows int) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(pngData)
	_, _ = fmt.Fprint(h, cols, rows)
	return h.Sum32()&0xffffff | 1
}

// sentImage is an image that a Screen has given to the terminal.
type sentImage struct {
	key  string
	data []byte
}

// passOnLocked gives the terminal what the vt cannot draw: modes, and images, each once.
func (s *Screen) passOnLocked(seq []byte) {
	keys, ok := bytes.CutPrefix(seq, []byte("\x1b_G"))
	if !ok {
		_, _ = s.out.Write(seq)
		return
	}
	keys, _, _ = bytes.Cut(keys, []byte(";"))
	if i := bytes.Index(keys, []byte("i=")); i >= 0 { // the parts after the first have no number
		key, _, _ := strings.Cut(string(keys[i:]), ",")
		s.imageKnown = slices.ContainsFunc(s.images, func(im sentImage) bool { return im.key == key })
		if !s.imageKnown {
			s.images = append(s.images, sentImage{key: key})
		}
	}
	if s.imageKnown || len(s.images) == 0 {
		return
	}
	last := &s.images[len(s.images)-1]
	last.data = append(last.data, seq...)
	total := 0
	for _, im := range s.images {
		total += len(im.data)
	}
	for total > maxImageCacheBytes && len(s.images) > 1 {
		total -= len(s.images[0].data)
		s.images = slices.Delete(s.images, 0, 1)
	}
	_, _ = s.out.Write(seq)
}

// imageCellRows shows raw, the bytes of an image, over at most maxCols x maxRows cells.
// There are none where the terminal has no pictures in cells.
func (lk *linker) imageCellRows(raw []byte, maxCols, maxRows int) []string {
	if !lk.imagesOn() || !lk.inCells.Load() {
		return nil
	}
	d := drawable(raw, lk.images, min(maxCellImageWidthPx, 16*maxCols), min(maxCellImageHeightPx, 32*maxRows))
	if !d.ok {
		return nil
	}
	cols, rows := imageCells(d.w, d.h, maxCols, maxRows)
	return kittyCells(d.data, cols, rows)
}

// Attached shows the images of the message that the user has just sent.
func (r *Renderer) Attached(images []llm.Image) {
	var b strings.Builder
	budget := maxImageBytesPerStream
	r.attached(&b, images, &budget)
	_, _ = io.WriteString(r.out, b.String())
}

func (r *Renderer) attached(b *strings.Builder, images []llm.Image, budget *int) {
	for _, img := range images {
		if *budget -= len(img.Data); *budget < 0 {
			return
		}
		for _, row := range r.links.imageCellRows(img.Data, min(maxCellImageCols, r.cols()-4), maxCellImageRows) {
			b.WriteString("  " + row + "\n")
		}
	}
}

// replaceImage shows seq in the cells of an image that was sent before.
func (s *Screen) replaceImage(key string, seq []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.images {
		if s.images[i].key == key {
			s.images[i].data = seq
			if s.on {
				_, _ = s.out.Write(seq)
			}
			return
		}
	}
}

// sendImagesLocked sends the images again: a terminal forgets them with the screen that
// they were on.
func (s *Screen) sendImagesLocked() {
	for _, im := range s.images {
		_, _ = s.out.Write(im.data)
	}
}
