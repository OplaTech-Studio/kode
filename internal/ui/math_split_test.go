package ui_test

import (
	"strings"
	"testing"
)

// A paragraph is shown row by row while it comes, and a row may not end inside a formula:
// both halves would stand there with their signs. A price holds nothing back.
func TestAFormulaThatBeginsWithANumberStaysWhole(t *testing.T) {
	t.Parallel()
	const text = `Check: 7.389056 + 2.718282 + 1.105171 = 11.212509; $7.389056 / 11.212509 \approx 0.6590$; the sum of all three is 1, and it costs $5 or $6 to try.`
	for _, chunk := range []int{1, 9, 0} {
		got := strings.Join(strings.Fields(renderMD(text+"\n", true, 72, chunk)), " ")
		if !strings.Contains(got, "; 7.389056/11.212509 ≈ 0.6590; the sum") || !strings.HasSuffix(got, "costs $5 or $6 to try.") {
			t.Errorf("in pieces of %d: %s", chunk, got)
		}
	}
}
