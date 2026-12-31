package web

import (
	"strings"
	"testing"
)

// readQR reads a QR code as a camera does, apart from finding it: the format, the mask, the
// bytes in their order, and the error correction, which has to find nothing to correct.
func readQR(t *testing.T, code [][]bool) string {
	t.Helper()
	version := (len(code) - 17) / 4
	b := qrBlocks[version-1]
	words := readWords(t, code, version, readFormat(t, code), b.blocks*(b.data+b.check))
	var data []byte
	for block := range b.blocks {
		var whole []byte
		for i := range b.data {
			whole = append(whole, words[i*b.blocks+block])
		}
		data = append(data, whole...)
		for i := range b.check {
			whole = append(whole, words[b.blocks*b.data+i*b.blocks+block])
		}
		root := byte(1)
		for range b.check { // each root of the generator is one of the block
			sum := byte(0)
			for _, w := range whole {
				sum = gfMul(sum, root) ^ w
			}
			if sum != 0 {
				t.Fatalf("version %d: block %d has errors", version, block)
			}
			root = gfMul(root, 2)
		}
	}
	if data[0]>>4 != 4 {
		t.Fatalf("mode %d, want bytes", data[0]>>4)
	}
	var text []byte
	for i := range int(data[0]&0xf)<<4 | int(data[1]>>4) {
		text = append(text, data[i+1]<<4|data[i+2]>>4)
	}
	return string(text)
}

// readFormat returns the mask.
func readFormat(t *testing.T, code [][]bool) int {
	t.Helper()
	size := len(code)
	side, top := 0, 0
	for i, y := range []int{0, 1, 2, 3, 4, 5, 7, 8, size - 7, size - 6, size - 5, size - 4, size - 3, size - 2, size - 1} {
		if code[y][8] {
			side |= 1 << i
		}
	}
	for i, x := range []int{size - 1, size - 2, size - 3, size - 4, size - 5, size - 6, size - 7, size - 8, 7, 5, 4, 3, 2, 1, 0} {
		if code[8][x] {
			top |= 1 << i
		}
	}
	format := side ^ 0x5412
	rest := format
	for i := 14; i >= 10; i-- {
		if rest>>i&1 > 0 {
			rest ^= 0x537 << (i - 10)
		}
	}
	if side != top || !code[size-8][8] || rest != 0 || format>>13 != 0 {
		t.Fatalf("the format reads %015b and %015b, rest %b: want error correction M", side, top, rest)
	}
	return format >> 10
}

func readWords(t *testing.T, code [][]bool, version, mask, total int) []byte {
	t.Helper()
	size, empty := len(code), newQR(version)
	words, bit := make([]byte, total), 0
	read := func(y, x int) {
		if empty.fixed[y][x] || bit >= 8*total {
			return
		}
		if code[y][x] != qrMask(mask, y, x) {
			words[bit/8] |= 0x80 >> (bit % 8)
		}
		bit++
	}
	up := true
	for right := size - 1; right > 0; right -= 2 {
		if right == 6 {
			right--
		}
		for i := range size {
			y := i
			if up {
				y = size - 1 - i
			}
			read(y, right)
			read(y, right-1)
		}
		up = !up
	}
	if bit != 8*total {
		t.Fatalf("version %d has room for %d bits, want %d", version, bit, 8*total)
	}
	return words
}

func TestAQRCodeSaysTheAddress(t *testing.T) {
	t.Parallel()
	for n := range 107 {
		text := strings.Repeat("https://kode.example.com/#K4TQ9XWM-", 4)[:n]
		code, err := QR(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := readQR(t, code); got != text {
			t.Errorf("%d bytes: it says %q", n, got)
		}
		for _, at := range [][2]int{{0, 0}, {0, len(code) - 7}, {len(code) - 7, 0}} {
			for i := range 7 {
				if !code[at[0]][at[1]+i] || !code[at[0]+6][at[1]+i] || !code[at[0]+i][at[1]] || code[at[0]+1][at[1]+1] || !code[at[0]+3][at[1]+3] {
					t.Fatalf("%d bytes: no eye at %v", n, at)
				}
			}
		}
	}
	// The small eye, which a reader needs from version 2 on: another program draws it this way.
	code, err := QR("https://kode.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	for y, want := range []string{"#####", "#   #", "# # #", "#   #", "#####"} {
		got := ""
		for x := range 5 {
			got += map[bool]string{true: "#", false: " "}[code[len(code)-9+y][len(code)-9+x]]
		}
		if got != want {
			t.Errorf("row %d of the small eye is %q, want %q", y, got, want)
		}
	}
	if _, err := QR(strings.Repeat("x", 107)); err == nil {
		t.Error("107 bytes fit")
	}
}
