package ui

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
)

// In fullscreen kode draws every row itself and scrolls them, so an image cannot lie
// over the screen as in classic mode. With kitty's Unicode placeholders it is text: the
// terminal gets the image once, and shows the part of it that a cell names. The cell is
// imageCell with two marks, for its row and its column, in a color that is the number of
// the image.
const (
	imageCell = "\U0010EEEE"
	// Those cells make room for a picture that one can read, as the view scrolls.
	maxCellImageCols     = 100
	maxCellImageRows     = 30
	maxCellImageWidthPx  = 1600
	maxCellImageHeightPx = 1200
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
	"\u0745\u0747\u0749\u074A")

// kittyCells are the rows that show a PNG over cols x rows cells. The first begins with
// the image itself. Its number comes from what it is, so that a Screen knows one that it
// has sent before.
func kittyCells(pngData []byte, cols, rows int) []string {
	cols, rows = min(cols, len(cellMarks)), min(rows, len(cellMarks))
	id := imageNumber(pngData, cols, rows)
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
