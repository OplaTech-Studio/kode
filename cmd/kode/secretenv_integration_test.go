//go:build integration && (darwin || linux)

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const ancestorEnvSubcommand = "__test-ancestor-env"

func init() { testSubcommands[ancestorEnvSubcommand] = printAncestorEnvHashes }

// valueHash is how the ancestor walk reports a string it read: never the
// string itself, so no real credential of the machine running the tests ends
// up in a request body or a log.
func valueHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// printAncestorEnvHashes walks from its parent up to init or launchd and, for
// each ancestor whose exec-time argv and environment it can read
// (kern.procargs2, /proc/<pid>/environ), prints the hash of every value.
func printAncestorEnvHashes() {
	out := bufio.NewWriter(os.Stdout)
	defer func() { _ = out.Flush() }()
	pid := os.Getppid()
	for range 32 {
		if pid <= 1 {
			return
		}
		block, err := execTimeEnvironment(pid)
		if err != nil {
			_, _ = fmt.Fprintf(out, "pid %d: unreadable (%v)\n", pid, err)
		} else {
			fields := bytes.Split(block, []byte{0})
			_, _ = fmt.Fprintf(out, "pid %d: %d strings\n", pid, len(fields))
			for _, f := range fields {
				_, v, _ := strings.Cut(string(f), "=")
				_, _ = fmt.Fprintln(out, valueHash(v))
			}
		}
		if pid, err = parentPID(pid); err != nil {
			_, _ = fmt.Fprintf(out, "parent unknown (%v)\n", err)
			return
		}
	}
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// An API key exported in the user's shell must not be readable by a command
// kode runs, even where the OS lets that command read its ancestors'
// exec-time environment: macOS with SIP disabled, where Seatbelt's
// process-info rules do not cover kern.procargs2, and Linux, where
// /proc/<pid>/environ of the same user is readable. kode itself must still
// authenticate with the key.
func TestSandboxedCommandCannotReadExportedAPIKeysFromKodesEnvironment(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir, userHome, repoDir := filepath.Join(base, "kode-home"), filepath.Join(base, "home"), filepath.Join(base, "repo")
	for _, d := range []string{userHome, filepath.Join(repoDir, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	marker := "sk-exported-" + randomHex(t)
	canary := "kode-canary-" + randomHex(t)

	command, err := json.Marshal(map[string]string{"command": self + " " + ancestorEnvSubcommand})
	if err != nil {
		t.Fatal(err)
	}
	callArgs, err := json.Marshal(string(command))
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		kodePID    int
		auth       []string
		bodies     []string
		kodeEnv    []byte
		kodeEnvErr error
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		turn := len(bodies) + 1
		bodies = append(bodies, string(body))
		auth = append(auth, r.Header.Get("Authorization"))
		if turn == 1 {
			// kode is alive and waiting for this answer: read the exec-time
			// environment it runs with, from outside any sandbox.
			kodeEnv, kodeEnvErr = execTimeEnvironment(kodePID)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{`data: {"choices":[{"delta":{"content":"walk done"}}]}`}
		if turn == 1 {
			frames = []string{`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"walk_1","type":"function","function":{"name":"bash","arguments":` + string(callArgs) + `}}]}}]}`}
		}
		frames = append(frames, `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, "data: [DONE]")
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	writeTestProviderConfig(t, homeDir, srv.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-p", "walk the ancestors", "--permission-mode", "auto", "--cwd", repoDir)
	cmd.Env = append(os.Environ(),
		execMainEnv+"=1", "GORACE=atexit_sleep_ms=0",
		"HOME="+userHome, "KODE_HOME="+homeDir,
		"KODE_API_KEY="+marker, "KODE_TEST_CANARY="+canary,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	mu.Lock()
	if err := cmd.Start(); err != nil {
		mu.Unlock()
		t.Fatalf("start kode: %v", err)
	}
	kodePID = cmd.Process.Pid
	mu.Unlock()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("kode -p: %v\nstderr: %s", err, stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || !strings.Contains(stdout.String(), "walk done") {
		t.Fatalf("kode made %d model requests, output %q, stderr %q; want the tool call and a final answer", len(bodies), stdout.String(), stderr.String())
	}
	for i, a := range auth {
		if a != "Bearer "+marker {
			t.Errorf("request %d did not authenticate with the exported key restored after the re-exec", i+1)
		}
	}

	if kodeEnvErr != nil {
		t.Fatalf("read kode's exec-time environment from the test: %v", kodeEnvErr)
	}
	if !bytes.Contains(kodeEnv, []byte(canary)) {
		t.Fatal("kode's exec-time environment lacks the canary variable, so the read proves nothing")
	}
	if bytes.Contains(kodeEnv, []byte(marker)) {
		t.Error("the exported API key is still in kode's exec-time environment, readable by every command it runs")
	}

	walk := bodies[1]
	if !strings.Contains(walk, "pid ") {
		t.Fatalf("the sandboxed ancestor walk did not run; tool result request: %.400q", walk)
	}
	for _, line := range strings.Split(walk, `\n`) {
		if strings.HasPrefix(line, "pid ") {
			line, _, _ = strings.Cut(line, `"`)
			t.Logf("ancestor %s", line)
		}
	}
	if strings.Contains(walk, valueHash(marker)) || strings.Contains(walk, marker) {
		t.Error("a sandboxed command read the exported API key from an ancestor's environment")
	}
}
