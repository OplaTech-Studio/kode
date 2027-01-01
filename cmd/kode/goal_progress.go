package main

import (
	"cmp"
	"crypto/sha256"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// everyRun matches the numbers that are others in each run of a check although nothing has
// changed: how long something took, when it was, addresses in memory and random names.
var everyRun = regexp.MustCompile(strings.Join([]string{
	`\d{4}-\d\d-\d\d(?:[T ]\d\d:\d\d(?::\d\d(?:[.,]\d+)?)?(?:Z|[+-]\d\d:?\d\d)?)?`,
	`\b\d{1,2}:\d\d:\d\d(?:[.,]\d+)?\b`,
	`(?:\d+h ?)?(?:\d+m(?:in)? ?)?\d+(?:\.\d+)? ?(?:[nuµμm]s|s|m|h|secs?|seconds?|mins?|minutes?|hours?|milliseconds?)\b`,
	`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f-]{22}`, `\b0x[0-9a-f]+\b`, `\b[0-9a-f]{9,}\b`, `\d{9,}`,
}, "|"))

// checkProgress sees whether a check that fails gets on, as "218 left" and then "205 left"
// does. It knows neither what its numbers count nor which way is the good one.
type checkProgress struct {
	// seen are the failures so far without their numbers, each with the lowest and the
	// highest number that stood in each place.
	seen map[[sha256.Size]byte][][2]float64
}

// gotOn reports whether failure tells of anything new: other words than all before it, or a
// number that is lower or higher than ever in its place. One that only goes up and down is
// new less and less often, and so nothing keeps a goal at full speed for ever that gets
// nowhere.
func (p *checkProgress) gotOn(failure string) bool {
	type line struct{ words, text string }
	var lines []line
	for text := range strings.Lines(everyRun.ReplaceAllString(failure, "~")) {
		lines = append(lines, line{anyNumber.ReplaceAllString(text, "0"), text})
	}
	// Tests that run side by side report in any order.
	slices.SortStableFunc(lines, func(a, b line) int { return cmp.Compare(a.words, b.words) })
	words := sha256.New()
	var numbers []float64
	for _, l := range lines {
		_, _ = words.Write([]byte(l.words))
		for _, digits := range anyNumber.FindAllString(l.text, -1) {
			n, _ := strconv.ParseFloat(digits, 64) // it is one
			numbers = append(numbers, n)
		}
	}
	key := [sha256.Size]byte(words.Sum(nil))
	were, known := p.seen[key]
	if !known {
		if p.seen == nil {
			p.seen = map[[sha256.Size]byte][][2]float64{}
		}
		were = make([][2]float64, len(numbers))
		for i, n := range numbers {
			were[i] = [2]float64{n, n}
		}
		p.seen[key] = were
		return true
	}
	isNew := false
	for i, n := range numbers { // the same words have as many
		isNew = isNew || n < were[i][0] || n > were[i][1]
		were[i] = [2]float64{min(n, were[i][0]), max(n, were[i][1])}
	}
	return isNew
}
