package codeindex_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// keyShapes are the private key armors: what follows BEGIN and END, and the
// lines that precede the base64 body.
var keyShapes = []struct{ label, preamble string }{
	{"RSA PRIVATE KEY", "Proc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\n"},
	{"OPENSSH PRIVATE KEY", ""},
	{"PGP PRIVATE KEY BLOCK", "Version: 2\n\n"},
}

// fakeKey returns a key block that is only shaped like one, and its body lines.
func fakeKey(label, preamble string, bodyLines int, terminated bool) (string, []string) {
	body := make([]string, bodyLines)
	for i := range body {
		body[i] = fmt.Sprintf("BODY%04d", i) + strings.Repeat("QUJD", 14)
	}
	if !terminated {
		body[bodyLines-1] = "c2hvcnRsYXN0bGluZQ=="
	}
	block := "-----BEGIN " + label + "-----\n" + preamble + strings.Join(body, "\n") + "\n"
	if terminated {
		block += "-----END " + label + "-----\n"
	}
	return block, body
}

// A file is cut into windows of 70 lines that are embedded and uploaded one by
// one, so no window may hold any of a key, wherever the key starts.
func TestPrivateKeyNeverReachesAChunk(t *testing.T) {
	t.Parallel()
	for _, shape := range keyShapes {
		for _, bodyLines := range []int{20, 100} {
			for _, terminated := range []bool{true, false} {
				block, body := fakeKey(shape.label, shape.preamble, bodyLines, terminated)
				for _, before := range []int{0, 30, 55, 64, 65, 66, 69, 70, 71, 130} {
					name := fmt.Sprintf("%s, %d lines, END %v, after %d lines", shape.label, bodyLines, terminated, before)
					checkNoKeyInChunks(t, name+", last in the file", strings.Repeat("option: value\n", before)+block, body)
					checkNoKeyInChunks(t, name, strings.Repeat("option: value\n", before)+block+"after: zebra-tail\n", body)
				}
			}
		}
	}
}

func checkNoKeyInChunks(t *testing.T, name, src string, body []string) {
	t.Helper()
	parsed, err := codeindex.ParseFile(context.Background(), "values.yaml", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Count(src, "\n"); parsed.LineCount != want {
		t.Errorf("%s: LineCount = %d, want %d", name, parsed.LineCount, want)
	}
	var all strings.Builder
	for _, c := range parsed.Chunks {
		all.WriteString(c.Content + "\n")
		if c.EndLine > parsed.LineCount {
			t.Errorf("%s: a chunk ends at line %d of %d", name, c.EndLine, parsed.LineCount)
		}
	}
	for _, line := range body {
		if strings.Contains(all.String(), line) {
			t.Errorf("%s: a chunk holds the key line %.8s", name, line)
			return
		}
	}
	if strings.HasSuffix(src, "zebra-tail\n") && !strings.Contains(all.String(), "zebra-tail") {
		t.Errorf("%s: the text after the key is lost", name)
	}
}

// A file that only mentions the BEGIN line keeps the rest of its text.
func TestMentionOfAKeyHeaderKeepsTheFile(t *testing.T) {
	t.Parallel()
	src := "# Keys\n\nThe file starts with -----BEGIN RSA PRIVATE KEY----- and\n\nnote: zebra-after-the-mention\n"
	parsed, err := codeindex.ParseFile(context.Background(), "notes.txt", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Chunks) != 1 || !strings.Contains(parsed.Chunks[0].Content, "zebra-after-the-mention") {
		t.Errorf("chunks = %+v", parsed.Chunks)
	}
}

func TestPrivateKeyAcrossChunksIsNotUploadedOrEmbedded(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	block, body := fakeKey("RSA PRIVATE KEY", "", 25, true)
	writeTree(t, repo, map[string]string{"values.yaml": strings.Repeat("option: value\n", 56) + "tls_block: |\n" + block})
	emb := &recordingEmbedder{}
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{embedder: emb})
	fx.settle(t)
	waitForEmbeddings(t, fx.idx)

	var sent []string
	for _, req := range fake.syncsSince(0) {
		for _, up := range req.Upserts {
			for _, c := range up.Chunks {
				sent = append(sent, c.Content)
			}
		}
	}
	if len(sent) == 0 {
		t.Fatal("nothing uploaded")
	}
	emb.mu.Lock()
	defer emb.mu.Unlock()
	out := strings.Join(append(sent, emb.inputs...), "\n")
	for _, line := range body {
		if strings.Contains(out, line) {
			t.Fatalf("key line %.8s left the machine", line)
		}
	}
}
