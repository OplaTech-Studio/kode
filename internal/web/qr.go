package web

import "errors"

// A QR code of ISO/IEC 18004 for a short address: bytes, error correction M, versions 1 to 6,
// which hold up to 106 bytes and need no version information.

// qrBlocks are, for each version, the error correction bytes of a block, the number of blocks
// and the data bytes of each.
var qrBlocks = [...]struct{ check, blocks, data int }{{10, 1, 16}, {16, 1, 28}, {26, 1, 44}, {18, 2, 32}, {24, 2, 43}, {16, 4, 27}}

var errTooLong = errors.New("the address is too long for a QR code")

// qrCode is a square of modules, true for a dark one.
type qrCode struct {
	size  int
	dark  [][]bool
	fixed [][]bool // those that hold no data
}

// QR returns the QR code of text, row by row, without the quiet zone around it.
func QR(text string) ([][]bool, error) {
	version := 0
	for i, b := range qrBlocks {
		if len(text)+2 <= b.blocks*b.data {
			version = i + 1
			break
		}
	}
	if version == 0 {
		return nil, errTooLong
	}
	words := qrWords(version, text)
	var best *qrCode
	for mask := range 8 {
		q := newQR(version)
		q.place(words, mask)
		q.format(mask)
		if best == nil || q.penalty() < best.penalty() {
			best = q
		}
	}
	return best.dark, nil
}

// qrWords are the bytes of text with the mode and length before them, padded, and the error
// correction, in the order in which they are placed.
func qrWords(version int, text string) []byte {
	b := qrBlocks[version-1]
	total := b.blocks * b.data
	data := make([]byte, 0, total)
	// Four bits say that bytes follow, eight say how many, four end them.
	last := byte(0x4)
	for _, c := range append([]byte{byte(len(text))}, text...) {
		data = append(data, last<<4|c>>4)
		last = c & 0xf
	}
	data = append(data, last<<4)
	for pad := byte(0xec); len(data) < total; pad ^= 0xec ^ 0x11 {
		data = append(data, pad)
	}
	checks := make([][]byte, b.blocks)
	for i := range checks {
		checks[i] = qrCheck(data[i*b.data:(i+1)*b.data], b.check)
	}
	out := make([]byte, 0, total+b.blocks*b.check)
	for i := range b.data {
		for block := range b.blocks {
			out = append(out, data[block*b.data+i])
		}
	}
	for i := range b.check {
		for block := range b.blocks {
			out = append(out, checks[block][i])
		}
	}
	return out
}

// gfMul multiplies in the field of 256 elements that QR codes use.
func gfMul(a, b byte) (p byte) {
	for ; b > 0; b >>= 1 {
		if b&1 > 0 {
			p ^= a
		}
		if a&0x80 > 0 {
			a = a<<1 ^ 0x1d
		} else {
			a <<= 1
		}
	}
	return p
}

// qrCheck returns the n Reed-Solomon bytes of data.
func qrCheck(data []byte, n int) []byte {
	poly, root := append(make([]byte, n-1), 1), byte(1) // without its leading 1
	for range n {
		for i := range poly {
			poly[i] = gfMul(poly[i], root)
			if i+1 < n {
				poly[i] ^= poly[i+1]
			}
		}
		root = gfMul(root, 2)
	}
	rest := make([]byte, n)
	for _, d := range data {
		factor := d ^ rest[0]
		rest = append(rest[1:], 0)
		for i := range rest {
			rest[i] ^= gfMul(poly[i], factor)
		}
	}
	return rest
}

func newQR(version int) *qrCode {
	q := &qrCode{size: 17 + 4*version}
	for range q.size {
		q.dark, q.fixed = append(q.dark, make([]bool, q.size)), append(q.fixed, make([]bool, q.size))
	}
	for i := range q.size { // the dotted lines that give the grid
		q.set(6, i, i%2 == 0)
		q.set(i, 6, i%2 == 0)
	}
	for _, at := range [][2]int{{3, 3}, {3, q.size - 4}, {q.size - 4, 3}} {
		q.eye(at[0], at[1], 4)
	}
	if version > 1 {
		q.eye(q.size-7, q.size-7, 2)
	}
	for i := range 9 { // kept for the format
		q.set(8, i, q.dark[8][i])
		q.set(i, 8, q.dark[i][8])
	}
	for i := range 8 {
		q.set(8, q.size-1-i, false)
		q.set(q.size-1-i, 8, false)
	}
	return q
}

func (q *qrCode) set(y, x int, dark bool) { q.dark[y][x], q.fixed[y][x] = dark, true }

// eye draws squares within each other around y, x: a large one, of reach 4 with its light
// edge, or a small one of reach 2.
func (q *qrCode) eye(y, x, reach int) {
	light := map[int]int{4: 2, 2: 1}[reach] // the square between the dark ones
	for dy := -reach; dy <= reach; dy++ {
		for dx := -reach; dx <= reach; dx++ {
			if y+dy >= 0 && y+dy < q.size && x+dx >= 0 && x+dx < q.size {
				ring := max(dy, -dy, dx, -dx)
				q.set(y+dy, x+dx, ring != light && ring != 4)
			}
		}
	}
}

func qrMask(mask, y, x int) bool {
	switch mask {
	case 0:
		return (y+x)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (y+x)%3 == 0
	case 4:
		return (y/2+x/3)%2 == 0
	case 5:
		return y*x%2+y*x%3 == 0
	case 6:
		return (y*x%2+y*x%3)%2 == 0
	}
	return ((y+x)%2+y*x%3)%2 == 0
}

// place writes words in columns of two from the lower right corner, up and down in turn.
func (q *qrCode) place(words []byte, mask int) {
	bit := 0
	for right := q.size - 1; right > 0; right -= 2 {
		if right == 6 {
			right--
		}
		for i := range q.size {
			y := i
			if (right+1)&2 == 0 {
				y = q.size - 1 - i
			}
			for x := right; x > right-2; x-- {
				if q.fixed[y][x] {
					continue
				}
				dark := bit < 8*len(words) && words[bit/8]>>(7-bit%8)&1 > 0
				q.dark[y][x] = dark != qrMask(mask, y, x)
				bit++
			}
		}
	}
}

// format writes twice which error correction and which mask the code has.
func (q *qrCode) format(mask int) {
	bits := mask // M is 00
	rest := bits
	for range 10 {
		rest = rest<<1 ^ rest>>9*0x537
	}
	bits = (bits<<10 | rest) ^ 0x5412
	on := func(i int) bool { return bits>>i&1 > 0 }
	for i := range 15 {
		y := i // down the left side, over the dotted line
		if i > 5 {
			y++
		}
		if i > 7 {
			y = q.size - 15 + i
		}
		q.set(y, 8, on(i))
		x := q.size - 1 - i // and along the top
		if i > 7 {
			x = 15 - i
		}
		if i > 8 {
			x = 14 - i
		}
		q.set(8, x, on(i))
	}
	q.set(q.size-8, 8, true)
}

// penalty says how hard the code is to read: long runs, blocks, what looks like an eye, and
// much more of one colour than of the other.
func (q *qrCode) penalty() (sum int) {
	total := 0
	for a := range q.size {
		row, column := q.dark[a], make([]bool, q.size)
		for b := range q.size {
			column[b] = q.dark[b][a]
			if row[b] {
				total++
			}
		}
		sum += linePenalty(row) + linePenalty(column)
	}
	for y := 1; y < q.size; y++ {
		for x := 1; x < q.size; x++ {
			if c := q.dark[y][x]; c == q.dark[y-1][x] && c == q.dark[y][x-1] && c == q.dark[y-1][x-1] {
				sum += 3
			}
		}
	}
	percent := total * 100 / (q.size * q.size)
	return sum + max(percent-50, 50-percent)/5*10
}

func linePenalty(line []bool) (sum int) {
	run, last := 0, 0
	for i, dark := range line {
		if i > 0 && dark != line[i-1] {
			run = 0
		}
		if run++; run == 5 {
			sum += 3
		} else if run > 5 {
			sum++
		}
		last = last << 1 & 0x7ff
		if dark {
			last |= 1
		}
		if i >= 10 && (last == 0x5d0 || last == 0x05d) { // an eye beside a light place
			sum += 40
		}
	}
	return sum
}
