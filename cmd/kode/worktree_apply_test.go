package main

import (
	"strings"
	"testing"
)

// A version may take the place of another one only when nothing of that one is lost with it.
func TestAVersionThatHasAllOfAnotherOne(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, was, now string
		want           bool
	}{
		"lines next to the change":                   {"a b c", "a B c", "a B 1 2 c", true},
		"the same":                                   {"a b c", "a B c", "a B c", true},
		"both made the file":                         {"", "a", "a b", true},
		"more of the common lines gone":              {"a b c", "a B c", "a B", true},
		"without the change":                         {"a b c", "a B c", "a 1 2 b c", false},
		"another change of the same line":            {"a b c", "a B c", "a X c", false},
		"a line that went is back":                   {"a b c", "a c", "a b 1 c", false},
		"a line that went is back at the end":        {"a b\n", "a", "1 a b", false},
		"a line that went is back, ending in \\r\\n": {"a\n b\n", "a\n", "a\r\n b\r\n", false},
		"one of two changes":                         {"a b c", "A b C", "A b c", false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := hasAllOf(strings.Split(tc.base, " "), strings.Split(tc.was, " "), strings.Split(tc.now, " ")); got != tc.want {
				t.Errorf("got %v", got)
			}
		})
	}
}
