package memory

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

const (
	// maxFileFacts is how many facts come with a file; memory_search has the rest.
	maxFileFacts = 3
	// fileFactsSearched is how many that hold the name of the file are looked at.
	fileFactsSearched = 40

	// Before the id of a fact and the name of a file in what a conversation has.
	factID  = "fact "
	factsOf = "facts of "
)

// FactNamer finds current facts with a word that begins with name.
type FactNamer interface {
	FactsNaming(ctx context.Context, name string, limit int) ([]FactRecord, error)
}

// FactsOfFile returns, for the model that reads the file rel of the workspace, the
// newest facts that name it and that its conversation does not have yet: a trap
// somebody noted is worth most to who opens the file. A file that is read in parts
// has them once. "" is for none.
func FactsOfFile(ctx context.Context, store FactNamer, rel string) string {
	known := agent.DeliveredRulesFromContext(ctx)
	if known.Has(factsOf + rel) {
		return ""
	}
	facts, err := store.FactsNaming(ctx, path.Base(rel), fileFactsSearched)
	if err != nil {
		return "" // the file is what was asked for
	}
	facts = slices.DeleteFunc(facts, func(f FactRecord) bool {
		return !namesFile(f.Subject+" "+f.Object+" "+f.Detail, rel) || known.Has(factID+f.ID)
	})
	if len(facts) == 0 {
		return ""
	}
	slices.SortStableFunc(facts, func(a, b FactRecord) int { return b.ValidFrom.Compare(a.ValidFrom) })
	facts = facts[:min(len(facts), maxFileFacts)]
	known.Claim([]string{factsOf + rel})
	tell(ctx, facts)
	clipFacts(facts)
	return ScrubSecrets(fmt.Sprintf("Memory has this about %s; verify it before relying on it.", path.Base(rel)) + factList(facts))
}

// namesFile reports whether text names the file rel: by its whole path, the end of
// that, or its name alone. The name may hold spaces.
func namesFile(text, rel string) bool {
	// Finder writes an accent in a name as a letter of its own, and a fact does not.
	text, rel = strings.ToLower(norm.NFC.String(text)), strings.ToLower(norm.NFC.String(rel))
	name := path.Base(rel)
	inPath := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-./@+", r)
	}
	for from := 0; ; {
		at := strings.Index(text[from:], name)
		if at < 0 {
			return false
		}
		at += from
		from = at + len(name)
		after := strings.TrimLeft(text[from:], ".") // the end of a sentence
		if r, _ := utf8.DecodeRuneInString(after); after != "" && inPath(r) {
			continue
		}
		if before, ok := strings.CutSuffix(text[:from], rel); ok { // its folders may hold spaces, too
			if r, _ := utf8.DecodeLastRuneInString(before); before == "" || r == '/' || !inPath(r) {
				return true
			}
		}
		dir := text[strings.LastIndexFunc(text[:at], func(r rune) bool { return !inPath(r) })+1 : at]
		dir = strings.TrimPrefix(dir, "./")
		if dir == "" || strings.HasSuffix(dir, "/") && (strings.HasSuffix("/"+rel, "/"+dir+name) || strings.HasSuffix(dir+name, "/"+rel)) {
			return true
		}
	}
}

// tell records that the conversation of the agent in ctx has facts from now on,
// until it is made shorter.
func tell(ctx context.Context, facts []FactRecord) {
	for _, f := range facts {
		agent.DeliveredRulesFromContext(ctx).Claim([]string{factID + f.ID})
	}
}
