package codeindex_test

import (
	"context"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestSQLOutlineKeepsQuotedIdentifiersWhole(t *testing.T) {
	t.Parallel()

	src := "CREATE TABLE \"user accounts\" (id INT);\n" +
		"CREATE TABLE \"odd;name\" (id INT);\n" +
		"CREATE TABLE \"public\".\"orders\" (id INT);\n" +
		"CREATE TABLE `shop`.`carts` (id INT);\n" +
		"CREATE TABLE plain (id INT);\n"
	parsed, err := codeindex.ParseFile(context.Background(), "", "quoted.sql", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, sym := range parsed.Symbols {
		names = append(names, sym.Name)
	}
	want := []string{"user accounts", "odd;name", "public.orders", "shop.carts", "plain"}
	if !slices.Equal(names, want) {
		t.Fatalf("quoted SQL names = %q, want %q", names, want)
	}
}
