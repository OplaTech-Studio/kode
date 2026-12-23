package sqlitegraph_test

import (
	"context"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestMemorySearchFindsNonASCIIText(t *testing.T) {
	g := openTestGraph(t, false)
	ctx := context.Background()
	for _, in := range []memory.FactInput{
		{Subject: "ServiceA", Relation: "note", Object: "alpha", Detail: "连接数据库失败时重试"},
		{Subject: "ServiceB", Relation: "note", Object: "beta", Detail: "Tiếng Việt là ngôn ngữ giao diện"},
	} {
		if _, err := g.UpsertFact(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, q, want string }{
		{"NFC", "Tiếng Việt", "ServiceB"},
		{"NFD", "Tie\u0302\u0301ng Vie\u0323\u0302t", "ServiceB"},
		{"no diacritics", "tieng viet", "ServiceB"},
		{"CJK run start", "连接", "ServiceA"},
		{"CJK inside run", "数据库", "ServiceA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts, err := g.Search(ctx, tc.q, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(facts) != 1 || facts[0].Subject != tc.want {
				t.Errorf("Search(%q) = %+v, want the fact about %s", tc.q, facts, tc.want)
			}
			view, err := g.Snapshot(ctx, memory.GraphQuery{Search: tc.q})
			if err != nil {
				t.Fatal(err)
			}
			if len(view.Edges) != 1 {
				t.Errorf("the graph for %q has %d facts, want 1", tc.q, len(view.Edges))
			}
		})
	}
}
