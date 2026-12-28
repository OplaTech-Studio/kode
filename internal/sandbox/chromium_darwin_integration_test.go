//go:build integration && darwin

package sandbox_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The browsers of Remotion and Playwright register a name for their own process id. No
// other name can be registered, or a command could answer in the place of another program.
func TestIntegrationOnlyChromiumsOwnNameIsRegistered(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	f := newDarwinFixture(t)
	const checkIn = `python3 -c 'import ctypes, sys
lib = ctypes.CDLL(None)
port = ctypes.c_uint()
print("result", lib.bootstrap_check_in(ctypes.c_uint.in_dll(lib, "bootstrap_port"), sys.argv[1].encode(), ctypes.byref(port)))' `
	for name, want := range map[string]bool{
		"org.chromium.Chromium.MachPortRendezvousServer.4242":   true,
		"org.chromium.Chromium.MachPortRendezvousServer.4242.x": false,
		"org.chromium.Chromium.Other.4242":                      false,
		"com.google.Chrome.MachPortRendezvousServer.4242":       false,
		"com.example.kode":                                      false,
	} {
		res := f.sh(t, checkIn+name)
		if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "result ") {
			t.Fatalf("%s: %d %s %s", name, res.ExitCode, res.Stdout, res.Stderr)
		}
		if got := strings.Contains(string(res.Stdout), "result 0\n"); got != want {
			t.Errorf("%s registered = %v, want %v: %s", name, got, want, res.Stdout)
		}
	}
}
