package textutil_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Output is read in pieces, and none may end in the middle of a character.
func TestACharacterCutAnywhereIsHeldBack(t *testing.T) {
	t.Parallel()
	const text = "a é ự ế 漢 🜁 z" // of one to four bytes
	for cut := range len(text) + 1 {
		piece := []byte(text[:cut])
		hold := textutil.CutRune(piece)
		if shown := string(piece[:len(piece)-hold]); !utf8.ValidString(shown) || !strings.HasPrefix(text, shown) || hold > 3 {
			t.Errorf("cut at %d: %d bytes held back, %q shown", cut, hold, shown)
		}
	}
	for _, broken := range []string{"x\xff", "x\xbb\xbb\xbb\xbb", "\xbb"} {
		if hold := textutil.CutRune([]byte(broken)); hold != 0 {
			t.Errorf("%q: %d bytes wait for what never comes", broken, hold)
		}
	}
}
