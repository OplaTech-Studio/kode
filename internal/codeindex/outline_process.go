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

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// OutlineSubcommand is the hidden kode command that reads one file from stdin,
// in the language of its argument, and writes the symbols as JSON.
const OutlineSubcommand = "__outline"

// Some texts have so many readings that a grammar needs memory for the square
// of their length: 24 KB of `b|b|b` took 1.2 GB in the Bash one. That happens
// within one step, which nothing can interrupt, so all but small files are
// parsed in a process of their own that ends at these limits. A file that
// reaches one has no outline. The time is that of the processor: on a busy
// machine an ordinary file takes many times as long by the clock, which
// maxHelperWait therefore only bounds.
const (
	maxInProcessParse = 12 << 10
	maxParseTime      = 3 * time.Second
	maxHelperWait     = 10 * maxParseTime
	maxParseMemory    = 512 << 20
)

func extractWithinLimits(ctx context.Context, selfExecutable, lang string, src []byte) (symbols []SymbolOutline, err error) {
	if selfExecutable != "" && len(src) > maxInProcessParse && hasGrammar(lang) {
		limited, cancel := context.WithTimeout(ctx, maxHelperWait)
		defer cancel()
		res, err := procgroup.Run(limited, procgroup.Spec{
			Path: selfExecutable, Args: []string{OutlineSubcommand, lang}, Stdin: src, Env: []string{},
		})
		if limited.Err() != nil || err == nil && res.ExitCode != 0 {
			return nil, ctx.Err()
		}
		if err == nil {
			// The answer of a file with very many names is cut at the limit for the output of
			// a process. As an error it would end the turn and the index of all other files.
			if json.Unmarshal(res.Stdout, &symbols) != nil {
				return nil, nil
			}
			return symbols, nil
		}
		// It did not start: an update of kode can have moved the file.
	}
	limited, cancel := context.WithTimeout(ctx, maxParseTime)
	defer cancel()
	symbols, err = extractLanguageSymbols(limited, lang, src)
	if limited.Err() != nil {
		return nil, ctx.Err()
	}
	return symbols, err
}

// RunOutlineHelper is OutlineSubcommand. It ends the process at maxParseTime
// and maxParseMemory.
func RunOutlineHelper(ctx context.Context, lang string, stdin io.Reader, stdout io.Writer) error {
	src, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read the file: %w", err)
	}
	go func() {
		defer crash.Recover()
		for range time.Tick(5 * time.Millisecond) {
			if spent, memory := usage(); spent > maxParseTime || memory > maxParseMemory {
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

// usage is the processor time the process has taken and the most memory, in
// bytes, that it has held: the parser allocates outside the Go heap.
func usage() (spent time.Duration, memory int64) {
	var used syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &used) != nil {
		return 0, 0
	}
	spent = time.Duration(used.Utime.Nano() + used.Stime.Nano())
	if runtime.GOOS == "darwin" {
		return spent, used.Maxrss
	}
	return spent, used.Maxrss << 10
}
