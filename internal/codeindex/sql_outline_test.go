package codeindex_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestSQLOutlineSkipsSemicolonsInsideCommentsAndQuotes(t *testing.T) {
	t.Parallel()

	src := "-- header; CREATE TABLE ignored_line (id INT);\n" +
		"CREATE TABLE \"users\" ( /* id; here */\n" +
		"  id INTEGER -- note; CREATE TABLE hidden (id INT);\n" +
		");\n" +
		"INSERT INTO \"users\" VALUES ('a;b', 'it''s');\n" +
		"/* CREATE TABLE hidden_block (id INT); */\n" +
		"CREATE OR REPLACE VIEW v_users AS SELECT * FROM \"users\";\n" +
		"CREATE FUNCTION add_one(x INT) RETURNS INT\n" +
		"BEGIN\n" +
		"  RETURN x;\n" +
		"END;\n" +
		"DROP TABLE \"users\";\n" +
		"CREATE PROCEDURE reset() BEGIN SELECT 1; END\n" +
		"not sql at all;\n"

	parsed, err := codeindex.ParseFile(context.Background(), "", "schema.sql", []byte(src))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	var got []string
	for _, sym := range parsed.Symbols {
		got = append(got, sym.Kind+":"+sym.Name)
	}
	for _, want := range []string{"table:users", "view:v_users", "func:add_one", "func:reset"} {
		if !slices.Contains(got, want) {
			t.Errorf("symbols = %v, missing %q", got, want)
		}
	}
	for _, bad := range []string{"hidden", "hidden_block", "ignored_line"} {
		for _, sym := range parsed.Symbols {
			if strings.Contains(sym.Name, bad) {
				t.Errorf("symbol %q came from a comment", sym.Name)
			}
		}
	}
	if len(parsed.Chunks) == 0 {
		t.Error("SQL source produced no chunks")
	}
}

func TestSQLOutlineKeepsUnterminatedLastStatement(t *testing.T) {
	t.Parallel()

	parsed, err := codeindex.ParseFile(context.Background(), "", "last.sql", []byte("CREATE TABLE last (id INT)"))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Symbols) != 1 || parsed.Symbols[0].Name != "last" || parsed.Symbols[0].StartLine != 1 {
		t.Fatalf("symbols = %+v, want the final statement", parsed.Symbols)
	}
}
