package dap_test

import (
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// hangAdapterSubcommand turns the test binary into a debug adapter that never
// speaks DAP and ignores SIGTERM: it records its pid and blocks forever.
const hangAdapterSubcommand = "__kode_dap_hang_adapter"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case sandbox.HelperSubcommand:
			code, err := sandbox.RunHelper(os.Args[2:])
			if err != nil {
				fmt.Fprintf(os.Stderr, "sandbox helper: %v\n", err)
			}
			os.Exit(code)
		case hangAdapterSubcommand:
			signal.Ignore(syscall.SIGTERM)
			if len(os.Args) > 2 {
				_ = os.WriteFile(os.Args[2], []byte(strconv.Itoa(os.Getpid())), 0o600)
			}
			for {
				time.Sleep(time.Hour)
			}
		}
	}
	os.Exit(m.Run())
}
