package codeindex_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/memory"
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
		{"python list", "i.py", "API_TOKENS = [\n    \"zebra-pass\",\n]\n"},
		{"python parenthesis", "j.py", "SECRET_KEY = (\n    \"zebra-pass\"\n)\n"},
		{"yaml list", "k.yaml", "passwords:\n  - zebra-pass\n"},
		{"cloudformation", "l.yaml", "DBPassword:\n  Type: String\n  Default: zebra-pass\n"},
		{"kubernetes secret", "m.yaml", "kind: Secret\nstringData:\n  DATABASE_URL: zebra-pass\n"},
		{"android string", "n.xml", "<string name=\"api_key\">zebra-pass</string>\n"},
		{"ios plist", "o.plist", "<key>ApiSecret</key>\n<string>zebra-pass</string>\n"},
		{"terraform heredoc", "p.tf", "password = <<EOT\nzebra-pass\nEOT\n"},
		{"yaml comment", "q.yaml", "password: # rotate monthly\n  zebra-pass\n"},
		{"curl token", "r.sh", "curl -H \"Authorization: Token zebra-pass\" https://example.test\n"},
		{"nginx header", "s.conf", "proxy_set_header Authorization \"Basic zebra-pass\";\n"},
		{"redis", "t.conf", "requirepass zebra-pass\n"},
		{"docker login", "u.sh", "docker login -p zebra-pass registry.example.test\n"},
		{"slack webhook", "v.yaml", "url: https://hooks.slack.com/services/T00000000/B00000000/zebra-passzebra-pass\n"},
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

// A file is cut into windows of 70 lines that are scrubbed one by one, so the
// name of a secret and its value can end up in different windows.
func TestPasswordSplitFromItsNameByAChunkBorderIsRedacted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, src string }{
		{"kubernetes env", "- name: DB_PASSWORD\n  value: zebra-pass\n"},
		{"json name and value", "\"name\": \"DB_PASSWORD\",\n\"value\": \"zebra-pass\"\n"},
		{"value on the next line", "password:\n  zebra-pass\n"},
		{"yaml block", "password: |\n  first line\n  second line\n  third line\n  fourth line\n  fifth line\n  sixth line\n  zebra-pass\n"},
		{"call over two lines", "os.Setenv(\"DB_PASSWORD\",\n\t\"zebra-pass\")\n"},
		{"terraform default", "variable \"db_password\" {\n  type = string\n  a = 1\n  b = 2\n  c = 3\n  d = 4\n  e = 5\n  default = \"zebra-pass\"\n}\n"},
		{"list", "API_TOKENS = [\n  \"a-1\",\n  \"b-2\",\n  \"c-3\",\n  \"zebra-pass\",\n]\n"},
		{"cloudformation", "DBPassword:\n  Type: String\n  a: 1\n  b: 2\n  c: 3\n  Default: zebra-pass\n"},
		{"heredoc", "password = <<EOT\n1\n2\n3\nzebra-pass\nEOT\n"},
		{"value after ||", "const jwtSecret =\n  process.env.JWT_SECRET ||\n  \"zebra-pass\";\n"},
		{"typed value on the next line", "const API_KEY: &str =\n    \"zebra-pass\";\n"},
		{"triple quotes", "password = \"\"\"\n1\n2\n3\nzebra-pass\n\"\"\"\n"},
		{"commented name", "- name: DB_PASSWORD # rotated\n  value: zebra-pass\n"},
		{"secret in a list", "kind: List\nitems:\n- kind: Secret\n  stringData:\n    a: b\n    c: d\n    e: f\n    URL: zebra-pass\n"},
		{"insert values", "INSERT INTO users (name, password)\nVALUES ('admin', 'zebra-pass');\n"},
		{"curl continuation", "curl https://example.test \\\n  -H a \\\n  -H b \\\n  -H c \\\n  -u admin:zebra-pass\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for before := 56; before <= 72; before++ {
				src := strings.Repeat("option: value\n", before) + tc.src + strings.Repeat("after: value\n", 40)
				parsed, err := codeindex.ParseFile(context.Background(), "", "deploy.yaml", []byte(src))
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range parsed.Chunks {
					if sent := memory.ScrubCode(c.Content); strings.Contains(sent, "zebra-pass") {
						t.Errorf("after %d lines, the chunk at line %d holds the password: %q", before, c.StartLine, sent)
					}
				}
			}
		})
	}
}
