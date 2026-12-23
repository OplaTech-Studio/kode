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
	parsed, err := codeindex.ParseFile(context.Background(), "", "values.yaml", []byte(src))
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
	// Without an END line there is no telling where the key stops.
	if strings.Contains(src, "-----END ") && strings.HasSuffix(src, "zebra-tail\n") && !strings.Contains(all.String(), "zebra-tail") {
		t.Errorf("%s: the text after the key is lost", name)
	}
}

// A file that only mentions the BEGIN line keeps the rest of its text.
func TestMentionOfAKeyHeaderKeepsTheFile(t *testing.T) {
	t.Parallel()
	src := "# Keys\n\nThe file starts with -----BEGIN RSA PRIVATE KEY----- and\n\nnote: zebra-after-the-mention\n"
	parsed, err := codeindex.ParseFile(context.Background(), "", "notes.txt", []byte(src))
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

// brokenKeys are blocks with no END line that can be read as one. body lists
// the key lines of each.
func brokenKeys(lines int) []struct {
	file, src string
	body      []string
} {
	full := make([]string, lines)
	for i := range full {
		full[i] = fmt.Sprintf("BODY%04d", i) + strings.Repeat("QUJD", 14)
	}
	narrow := make([]string, lines)
	quoted, listed := "", ""
	for i := range narrow {
		narrow[i] = fmt.Sprintf("WRAP%04d", i) + strings.Repeat("QUJD", 6)
		quoted += "  \"" + narrow[i] + "\",\n"
		listed += "  - " + narrow[i] + "\n"
	}
	begin, end := "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY----"
	body := strings.Join(full, "\n") + "\n"
	return []struct {
		file, src string
		body      []string
	}{
		{"comment.txt", begin + "\n# rotated 2024-01\n" + body, full},
		{"quoted.json", "{\"key\": [\n  \"" + begin + "\",\n" + quoted + "]}\n", narrow},
		{"listed.yaml", "tls:\n  - " + begin + "\n" + listed, narrow},
		{"dash.txt", begin + "\nX-Custom: yes\n" + body + end + "\n", full},
		{"tail.py", "KEY = [\n  \"" + begin + "\",\n  \"c2hvcnQ" + strings.Repeat("QUJD", 10) + "\",\n  \"c2hvcnRsYXN0\",\n]\n", []string{"c2hvcnRsYXN0"}},
		{"escaped.go", "package k\n\nconst k = \"" + begin + "\\n" + strings.Join(full[:2], "\\n") + "\"\n", full[:2]},
	}
}

// uploadedText is the chunk text the server was sent, by file.
func uploadedText(f *strictCodeServer) map[string]string {
	sent := map[string]string{}
	for _, req := range f.syncsSince(0) {
		for _, up := range req.Upserts {
			for _, c := range up.Chunks {
				sent[up.RelPath] += c.Content + "\n"
			}
		}
	}
	return sent
}

func TestPrivateKeyWithoutAnEndLineIsNotUploadedOrEmbedded(t *testing.T) {
	t.Parallel()
	for _, lines := range []int{12, 100} {
		t.Run(fmt.Sprintf("%d lines", lines), func(t *testing.T) {
			t.Parallel()
			fake, srv := newStrictCodeServer(t)
			repo := filepath.Join(t.TempDir(), "repo")
			files := map[string]string{}
			for _, k := range brokenKeys(lines) {
				files[k.file] = k.src
			}
			writeTree(t, repo, files)
			emb := &recordingEmbedder{}
			fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{embedder: emb})
			fx.settle(t)
			waitForEmbeddings(t, fx.idx)

			emb.mu.Lock()
			defer emb.mu.Unlock()
			sent := uploadedText(fake)
			all := strings.Join(emb.inputs, "\n")
			for _, k := range brokenKeys(lines) {
				leaked := 0
				for _, line := range k.body {
					if strings.Contains(sent[k.file]+all, line) {
						leaked++
					}
				}
				if leaked > 0 {
					t.Errorf("%s: %d of %d key lines left the machine", k.file, leaked, len(k.body))
				}
			}
		})
	}
}
