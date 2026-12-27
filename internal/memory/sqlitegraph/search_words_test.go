package sqlitegraph_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestSearchFindsWordsHoweverTheyAreTyped(t *testing.T) {
	t.Parallel()
	g := openTestGraph(t, false)
	for _, f := range []memory.FactInput{
		{Subject: "\u0110\u1eb7ng", Relation: "owns", Object: "n\u1ed9i dung"}, {Subject: "MySQLite", Relation: "stores", Object: "Data"},
	} {
		if _, err := g.UpsertFact(t.Context(), f); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"dang": "\u0110\u1eb7ng", "\u0110\u1eb7ng": "\u0110\u1eb7ng", "\u0111ang": "\u0110\u1eb7ng", "noi dung": "\u0110\u1eb7ng", "\u0111ung": "\u0110\u1eb7ng",
		"SQL": "MySQLite", "what does the storage layer keep for its own SQL": "MySQLite", // the ninth word counts, too
	} {
		if hits, err := g.Search(t.Context(), query, 5); err != nil || len(hits) != 1 || hits[0].Subject != want {
			t.Errorf("%q finds %+v, %v; want %s", query, hits, err, want)
		}
	}
}
