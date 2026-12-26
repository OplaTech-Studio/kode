//go:build cgo

package codeindex

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A parse that is cut short reports the cancellation and no symbols, so the
// index leaves the file out instead of storing what half a parse found. The
// public entry for this is the outline subprocess, whose RunOutlineHelper arms
// a goroutine that ends the calling process at the processor time and memory
// limits of a throwaway helper, so the parse is asked here directly.
func TestAParseCutShortByItsContextYieldsNoSymbols(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	src := []byte("package p\n" + strings.Repeat("func f() {}\n", 2_000))
	syms, err := extractLanguageSymbols(ctx, "go", src)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("extractLanguageSymbols() error = %v, want %v", err, context.Canceled)
	}
	if len(syms) != 0 {
		t.Errorf("extractLanguageSymbols() = %d symbols, want none", len(syms))
	}
}
