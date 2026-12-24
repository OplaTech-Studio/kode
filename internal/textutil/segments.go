package textutil

import "strings"

// PathSegments splits a slash path, leaving out empty and "." segments.
func PathSegments(p string) []string {
	var out []string
	for seg := range strings.SplitSeq(p, "/") {
		if seg != "" && seg != "." {
			out = append(out, seg)
		}
	}
	return out
}

// MatchSegments matches path segments against pattern segments, where "**"
// spans zero or more of them and match decides on one. Results are memoized per
// pair of offsets, so many "**" cost O(len(pat) * len(cand)^2) instead of
// exponential time.
func MatchSegments(pat, cand []string, match func(pat, name string) bool) bool {
	memo := make([]int8, (len(pat)+1)*(len(cand)+1)) // 0 unknown, 1 match, -1 no match
	var from func(i, j int) bool
	from = func(i, j int) bool {
		key := i*(len(cand)+1) + j
		if memo[key] != 0 {
			return memo[key] > 0
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(cand)
		case pat[i] == "**":
			for k := j; k <= len(cand) && !ok; k++ {
				ok = from(i+1, k)
			}
		case j < len(cand):
			ok = match(pat[i], cand[j]) && from(i+1, j+1)
		}
		memo[key] = -1
		if ok {
			memo[key] = 1
		}
		return ok
	}
	return from(0, 0)
}
