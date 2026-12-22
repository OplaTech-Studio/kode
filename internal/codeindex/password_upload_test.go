package codeindex_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// A password literal is redacted before upload and embedding, in the chunk and
// in the symbol name, in every assignment form of the parsed languages.
func TestPasswordLiteralsLeaveTheMachineRedacted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, file, src string }{
		{"go const", "a.go", "package a\n\nconst password = \"zebra-pass\"\n"},
		{"go short declaration", "b.go", "package b\n\nfunc f() {\n\tpassword := \"zebra-pass\"\n\t_ = password\n}\n"},
		{"go typed var", "c.go", "package c\n\nvar password string = \"zebra-pass\"\n"},
		{"typescript annotation", "d.ts", "export const password: string = \"zebra-pass\";\n"},
		{"python annotation", "e.py", "password: str = \"zebra-pass\"\n"},
		{"yaml", "f.yaml", "password: zebra-pass\n"},
		{"json", "g.json", "{\"password\": \"zebra-pass\"}\n"},
		{"markdown heading", "h.md", "# password: zebra-pass\n\nbody\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake, srv := newStrictCodeServer(t)
			repo := filepath.Join(t.TempDir(), "repo")
			writeTree(t, repo, map[string]string{tc.file: tc.src})
			emb := &recordingEmbedder{}
			fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{embedder: emb})
			fx.settle(t)
			waitForEmbeddings(t, fx.idx)

			var sent []string
			for _, req := range fake.syncsSince(0) {
				for _, up := range req.Upserts {
					for _, c := range up.Chunks {
						sent = append(sent, c.SymbolName+"\n"+c.Content)
					}
				}
			}
			emb.mu.Lock()
			defer emb.mu.Unlock()
			if len(sent) == 0 || len(emb.inputs) == 0 {
				t.Fatalf("uploaded %d chunks, embedded %d", len(sent), len(emb.inputs))
			}
			for _, out := range append(sent, emb.inputs...) {
				if strings.Contains(out, "zebra-pass") {
					t.Errorf("left the machine: %q", out)
				}
			}
		})
	}
}
