package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestDebugAdapterTrustPinsWorktreeBinaryPathAndSHA256(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	trustPath := config.DebugTrustPath(config.WorkspacePaths{ProjectStateDir: dir})
	if trustPath != filepath.Join(dir, "debug-trust.yaml") {
		t.Fatalf("DebugTrustPath = %q", trustPath)
	}

	const (
		wtA  = "/projects/repo-a"
		wtB  = "/projects/repo-b"
		binA = "/usr/local/bin/dlv"
		binB = "/opt/homebrew/bin/dlv"
		sum1 = "1111111111111111111111111111111111111111111111111111111111111111"
		sum2 = "2222222222222222222222222222222222222222222222222222222222222222"
	)

	if ok, err := config.IsDebugAdapterTrusted(trustPath, wtA, binA, sum1); err != nil || ok {
		t.Fatalf("missing file must be untrusted, got (%v, %v)", ok, err)
	}
	if err := config.SaveDebugAdapterTrust(trustPath, wtA, binA, sum1); err != nil {
		t.Fatalf("SaveDebugAdapterTrust: %v", err)
	}

	info, err := os.Stat(trustPath)
	if err != nil {
		t.Fatalf("stat trust file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("trust file perm = %04o, want 0600", perm)
	}

	if ok, err := config.IsDebugAdapterTrusted(trustPath, wtA, binA, sum1); err != nil || !ok {
		t.Fatalf("exact match must be trusted, got (%v, %v)", ok, err)
	}
	if ok, err := config.IsDebugAdapterTrusted(trustPath, wtA, binA, sum2); err != nil || ok {
		t.Fatalf("modified binary sha256 must invalidate trust, got (%v, %v)", ok, err)
	}
	if ok, err := config.IsDebugAdapterTrusted(trustPath, wtA, binB, sum1); err != nil || ok {
		t.Fatalf("different binary path must not match prior trust, got (%v, %v)", ok, err)
	}
	if ok, err := config.IsDebugAdapterTrusted(trustPath, wtB, binA, sum1); err != nil || ok {
		t.Fatalf("different worktree must not match prior trust, got (%v, %v)", ok, err)
	}
}
