package codeindex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// OutlineSubcommand is the hidden kode command that reads one file from stdin,
// in the language of its argument, and writes the symbols as JSON.
const OutlineSubcommand = "__outline"

// Some texts have so many readings that a grammar needs memory for the square
// of their length: 24 KB of `b|b|b` took 1.2 GB in the Bash one. That happens
// within one step, which nothing can interrupt, so all but small files are
// parsed in a process of their own that ends at these limits. A file that
// reaches one has no outline.
const (
	maxInProcessParse = 12 << 10
	maxParseTime      = 3 * time.Second
	maxParseMemory    = 512 << 20
)

func extractWithinLimits(ctx context.Context, selfExecutable, lang string, src []byte) (symbols []SymbolOutline, err error) {
	limited, cancel := context.WithTimeout(ctx, maxParseTime)
	defer cancel()
	defer func() {
		if limited.Err() != nil {
			symbols, err = nil, ctx.Err()
		}
	}()
	if selfExecutable != "" && len(src) > maxInProcessParse && hasGrammar(lang) {
		res, err := procgroup.Run(limited, procgroup.Spec{
			Path: selfExecutable, Args: []string{OutlineSubcommand, lang}, Stdin: src, Env: []string{},
		})
		if limited.Err() != nil || err == nil && res.ExitCode != 0 {
			return nil, nil
		}
		if err == nil {
			err = json.Unmarshal(res.Stdout, &symbols)
			return symbols, err
		}
		// It did not start: an update of kode can have moved the file.
	}
	return extractLanguageSymbols(limited, lang, src)
}

// RunOutlineHelper is OutlineSubcommand. It ends the process at maxParseMemory.
func RunOutlineHelper(ctx context.Context, lang string, stdin io.Reader, stdout io.Writer) error {
	src, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read the file: %w", err)
	}
	go func() {
		for range time.Tick(5 * time.Millisecond) {
			if peakMemory() > maxParseMemory {
				os.Exit(1)
			}
		}
	}()
	symbols, err := extractLanguageSymbols(ctx, lang, src)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(symbols)
}

// peakMemory is the most memory the process has held, in bytes: the parser
// allocates outside the Go heap.
func peakMemory() int64 {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return usage.Maxrss
	}
	return usage.Maxrss << 10
}
