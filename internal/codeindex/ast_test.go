package codeindex_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestParseFileMultiLanguageTreeSitterOutlinesAndChunks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		path        string
		src         string
		wantLang    string
		wantSymbols []string
	}{
		{
			path:     "internal/retry/retry.go",
			wantLang: "go",
			src: `package retry

type Config struct {
	MaxAttempts int
}

type Runner interface {
	Do() error
}

func Backoff(attempt int) int {
	return attempt * 10
}

func (c *Config) Validate() error {
	return nil
}
`,
			wantSymbols: []string{"Config", "Runner", "Backoff", "Validate"},
		},
		{
			path:     "web/src/client.tsx",
			wantLang: "tsx",
			src: `export interface Props {
  title: string;
}

export class ApiClient {
  async fetchItems(limit: number): Promise<string[]> {
    return [];
  }
}

export function HeaderView(p: Props) {
  return <div>{p.title}</div>;
}
`,
			wantSymbols: []string{"Props", "ApiClient", "fetchItems", "HeaderView"},
		},
		{
			path:     "scripts/worker.js",
			wantLang: "javascript",
			src: `function normalizeItem(raw) {
  return raw.trim();
}

export const runBatch = async (items) => {
  return items.map(normalizeItem);
};
`,
			wantSymbols: []string{"normalizeItem", "runBatch"},
		},
		{
			path:     "ml/pipeline.py",
			wantLang: "python",
			src: `class FeatureStore:
    def load_frame(self, name: str) -> list:
        return []

def train_model(epochs: int) -> float:
    return 0.99
`,
			wantSymbols: []string{"FeatureStore", "load_frame", "train_model"},
		},
		{
			path:     "engine/src/lib.rs",
			wantLang: "rust",
			src: `pub struct Indexer {
    cap: usize,
}

pub trait Searchable {
    fn query(&self, term: &str) -> usize;
}

impl Indexer {
    pub fn new(cap: usize) -> Self {
        Self { cap }
    }
}

pub fn rank_rrf(k: f64, rank: usize) -> f64 {
    1.0 / (k + rank as f64)
}
`,
			wantSymbols: []string{"Indexer", "Searchable", "new", "rank_rrf"},
		},
		{
			path:     "db/schema.sql",
			wantLang: "sql",
			src: `CREATE TABLE merkle_files (
    worktree_root TEXT NOT NULL,
    rel_path TEXT NOT NULL,
    PRIMARY KEY (worktree_root, rel_path)
);

CREATE INDEX idx_merkle_path ON merkle_files(rel_path);
`,
			wantSymbols: []string{"merkle_files", "idx_merkle_path"},
		},
		{
			path:     "hack/deploy.sh",
			wantLang: "bash",
			src: `#!/usr/bin/env zsh
check_prereqs() {
  command -v go >/dev/null
}

build_release() {
  go build ./cmd/kode
}
`,
			wantSymbols: []string{"check_prereqs", "build_release"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			parsed, err := codeindex.ParseFile(context.Background(), "", tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("codeindex.ParseFile(%s): %v", tc.path, err)
			}
			if parsed.Language != tc.wantLang {
				t.Errorf("Language = %q, want %q", parsed.Language, tc.wantLang)
			}

			gotNames := make([]string, 0, len(parsed.Symbols))
			for _, sym := range parsed.Symbols {
				gotNames = append(gotNames, sym.Name)
				if sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
					t.Errorf("invalid line range on symbol %+v", sym)
				}
			}

			for _, want := range tc.wantSymbols {
				found := false
				for _, got := range gotNames {
					if got == want || strings.HasSuffix(got, "."+want) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: missing symbol %q in extracted symbols %v", tc.path, want, gotNames)
				}
			}

			if len(parsed.Chunks) == 0 {
				t.Fatalf("%s: expected non-empty AST chunks", tc.path)
			}
			for _, ch := range parsed.Chunks {
				if ch.StartLine <= 0 || ch.EndLine < ch.StartLine || strings.TrimSpace(ch.Content) == "" || ch.ContentSHA256 == "" {
					t.Errorf("%s: malformed chunk %+v", tc.path, ch)
				}
			}
		})
	}
}

func TestReadOutlineReducesTokensByMoreThan85PercentComparedToFullFile(t *testing.T) {
	t.Parallel()

	var sb strings.Builder
	sb.WriteString("package service\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\n")
	sb.WriteString("type OrderRepository struct {\n\tdsn string\n\tmaxPool int\n}\n\n")

	for i := 1; i <= 8; i++ {
		_, _ = fmt.Fprintf(&sb, "func (r *OrderRepository) ProcessStep%d(ctx context.Context, inputID string, retryLimit int) (string, error) {\n", i)
		for line := 1; line <= 26; line++ {
			_, _ = fmt.Fprintf(&sb, "\t// internal business validation logic line %02d inside ProcessStep%d checking invariants\n", line, i)
		}
		sb.WriteString("\treturn fmt.Sprintf(\"%s-%d\", inputID, retryLimit), nil\n}\n\n")
	}

	fullContent := sb.String()
	parsed, err := codeindex.ParseFile(context.Background(), "", "internal/order/repo.go", []byte(fullContent))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(parsed.Symbols) != 9 {
		t.Fatalf("len(Symbols) = %d, want 9 (1 struct + 8 methods)", len(parsed.Symbols))
	}

	outlineText := codeindex.FormatOutline("internal/order/repo.go", parsed)

	fullTokens := (len(fullContent) + 3) / 4
	outlineTokens := (len(outlineText) + 3) / 4
	reductionPct := (1.0 - float64(outlineTokens)/float64(fullTokens)) * 100.0

	t.Logf("read_outline token benchmark: full=%d tokens (%d bytes) vs outline=%d tokens (%d bytes) -> -%.1f%%",
		fullTokens, len(fullContent), outlineTokens, len(outlineText), reductionPct)

	if reductionPct <= 85.0 {
		t.Fatalf("read_outline reduction = %.1f%%, must exceed 85.0%%\noutline:\n%s", reductionPct, outlineText)
	}
}
