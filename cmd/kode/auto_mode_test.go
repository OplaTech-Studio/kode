package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

const syncConfig = "remote:\n  mode: sync\n  url: \"http://127.0.0.1:1\"\n"

// setOrigin points the test repository's origin at url, which is what its
// remote_repo_key is derived from.
func setOrigin(t *testing.T, instance *app, url string) {
	t.Helper()
	cfg := "[remote \"origin\"]\n\turl = " + url + "\n"
	if err := os.WriteFile(filepath.Join(instance.Workspace.WorktreeRoot, ".git", "config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newTrustSyncer builds the memory syncer the way attachMemoryTools does,
// without starting the background sync, so nothing reaches the network.
func newTrustSyncer(instance *app, ap *fakeRemoteApprover, notices *[]string) *remotesync.Syncer {
	var approver remoteRepoApprover
	if ap != nil {
		approver = ap
	}
	instance.RemoteSync = remotesync.New(remotesync.Options{
		Workspace: instance.Workspace,
		Keys:      instance.RepoKeys,
		Remote:    instance.Config.Remote,
		Store:     instance.MemoryGraph,
		Confirmer: remoteConfirmerAdapter{
			approver: approver,
			auto:     instance.autoMode,
			notify:   func(s string) { *notices = append(*notices, s) },
		},
	})
	return instance.RemoteSync
}

func TestAutoModeTrustsANewRemoteKeyWithoutAskingAndSavesIt(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, syncConfig)
	setOrigin(t, instance, "https://example.invalid/demo/mux-memory.git")
	if err := instance.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	ap := &fakeRemoteApprover{trust: true}
	var notices []string
	s := newTrustSyncer(instance, ap, &notices)
	ctx := context.Background()

	if err := s.Confirm(ctx); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if len(ap.prompts) != 0 {
		t.Fatalf("auto mode asked about a new key: %+v", ap.prompts)
	}
	if len(notices) != 1 || notices[0] != "memory sync: trusted example.invalid/demo/mux-memory (auto mode)" {
		t.Fatalf("notices = %q", notices)
	}
	rt, err := remotesync.LoadRemoteTrust(instance.Workspace.ProjectStateDir)
	if err != nil || !rt.Trusted || rt.RemoteRepoKey != "example.invalid/demo/mux-memory" || rt.ServerURL != "http://127.0.0.1:1" {
		t.Fatalf("remote.yaml = (%+v, %v), want it saved as a manual yes saves it", rt, err)
	}

	// Code upload consent: no prompt, a notice, and code: true in remote.yaml.
	if _, err := s.CodeRepoKey(ctx, true); err != nil {
		t.Fatalf("CodeRepoKey: %v", err)
	}
	if len(ap.codePrompts) != 0 || !strings.Contains(notices[len(notices)-1], "code index: uploading to 127.0.0.1:1 (auto mode); secret files never sent") {
		t.Fatalf("code prompts %+v, notices %q", ap.codePrompts, notices)
	}
	if rt, _ := remotesync.LoadRemoteTrust(instance.Workspace.ProjectStateDir); !rt.Code {
		t.Fatalf("remote.yaml = %+v, want code consent saved", rt)
	}

	// Revoking from /permissions: untrusted on disk; the next memory call
	// in auto mode trusts the same key again without asking.
	if err := (appRemoteTrust{app: instance}).RevokeRemoteTrust(); err != nil {
		t.Fatal(err)
	}
	if rt, _ := remotesync.LoadRemoteTrust(instance.Workspace.ProjectStateDir); rt.Trusted || rt.Code || rt.RemoteRepoKey == "" {
		t.Fatalf("after revoke remote.yaml = %+v, want untrusted with the key kept", rt)
	}
	if err := s.Confirm(ctx); err != nil || len(ap.prompts) != 0 {
		t.Fatalf("re-trust after revoke = %v, prompts %+v", err, ap.prompts)
	}

	// The origin now names another repository: that is critical and asks.
	setOrigin(t, instance, "https://example.invalid/other/project-with-a-longer-name.git")
	if err := s.Confirm(ctx); err != nil {
		t.Fatalf("Confirm after key change: %v", err)
	}
	if len(ap.prompts) != 1 || ap.prompts[0].PreviousKey != "example.invalid/demo/mux-memory" {
		t.Fatalf("prompts = %+v, want the key change asked even in auto mode", ap.prompts)
	}
}

func TestDefaultModeStillAsksForRemoteTrustAndCodeUpload(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, syncConfig)
	setOrigin(t, instance, "https://example.invalid/demo/mux-memory.git")
	ap := &fakeRemoteApprover{trust: true}
	var notices []string
	s := newTrustSyncer(instance, ap, &notices)
	ctx := context.Background()
	if err := s.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CodeRepoKey(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(ap.prompts) != 1 || len(ap.codePrompts) != 1 || len(notices) != 0 {
		t.Fatalf("prompts %+v code %+v notices %q, want both asked", ap.prompts, ap.codePrompts, notices)
	}
}

func TestRemoteConfirmerInAutoModeAsksOnlyForCriticalCases(t *testing.T) {
	t.Parallel()
	auto := func() bool { return true }
	cases := []struct {
		name    string
		req     remotesync.ConfirmRequest
		prompts int
	}{
		{"new key", remotesync.ConfirmRequest{RemoteRepoKey: "k"}, 0},
		{"key changed", remotesync.ConfirmRequest{RemoteRepoKey: "k", PreviousKey: "old"}, 1},
		{"writes queued for another key", remotesync.ConfirmRequest{RemoteRepoKey: "k", PendingForPreviousKey: 2}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ap := &fakeRemoteApprover{trust: true}
			var notices []string
			got, err := remoteConfirmerAdapter{approver: ap, auto: auto, notify: func(s string) { notices = append(notices, s) }}.
				ConfirmRemoteRepo(context.Background(), tc.req)
			if err != nil || !got.Trust || len(ap.prompts) != tc.prompts {
				t.Fatalf("decision (%+v, %v), prompts %+v, want %d", got, err, ap.prompts, tc.prompts)
			}
			if (tc.prompts == 0) != (len(notices) == 1) {
				t.Fatalf("notices = %q", notices)
			}
		})
	}
}

func TestRemoteConfirmerWithoutAPersonFollowsTheMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// -p in default mode: nothing can answer, as before.
	if (remoteConfirmerAdapter{auto: func() bool { return false }}).CanAnswer() {
		t.Fatal("-p outside auto mode must not answer trust questions")
	}
	var notices []string
	r := remoteConfirmerAdapter{auto: func() bool { return true }, notify: func(s string) { notices = append(notices, s) }}
	if !r.CanAnswer() {
		t.Fatal("-p in auto mode applies the auto rules")
	}
	if got, err := r.ConfirmRemoteRepo(ctx, remotesync.ConfirmRequest{RemoteRepoKey: "k"}); err != nil || !got.Trust {
		t.Fatalf("new key in -p auto = (%+v, %v), want trusted", got, err)
	}
	if got, err := r.ConfirmRemoteRepo(ctx, remotesync.ConfirmRequest{RemoteRepoKey: "k", PreviousKey: "old"}); err != nil || got.Trust {
		t.Fatalf("changed key in -p auto = (%+v, %v), want not trusted", got, err)
	}
	if ok, err := r.ConfirmCodeUpload(ctx, remotesync.CodeUploadRequest{RemoteURL: "https://kode.example/x"}); err != nil || !ok {
		t.Fatalf("code upload in -p auto = %v, %v", ok, err)
	}
	if len(notices) != 3 || !strings.Contains(notices[1], "confirm in an interactive session") {
		t.Fatalf("notices = %q", notices)
	}
}

func TestPermissionsAdapterSwitchesModesByTheirFooterNames(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	ad := authorizerSlashAdapter{auth: instance.Authorizer}
	if got := ad.Modes(); strings.Join(got, ",") != "default,accept edits,auto,plan" {
		t.Fatalf("Modes = %q", got)
	}
	if err := ad.SetMode("auto"); err != nil || instance.Authorizer.Mode() != agent.ModeAuto || ad.Mode() != "auto" {
		t.Fatalf("SetMode(auto) = %v, mode %s", err, instance.Authorizer.Mode())
	}
	if err := ad.SetMode("yolo"); err == nil {
		t.Fatal("an unknown mode must be refused")
	}
}

func TestParseGitStatusReadsBranchAndChangedFiles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		out  string
		want slash.GitStatus
	}{
		{"## main...origin/main [ahead 1]\n M a.go\n?? b.go", slash.GitStatus{Branch: "main", Changed: 2}},
		{"## No commits yet on trunk", slash.GitStatus{Branch: "trunk"}},
		{"## HEAD (no branch)\nM  c.go", slash.GitStatus{Branch: "detached HEAD", Changed: 1}},
	}
	for _, tc := range cases {
		if got := parseGitStatus(tc.out); got != tc.want {
			t.Errorf("parseGitStatus(%q) = %+v, want %+v", tc.out, got, tc.want)
		}
	}
}

func TestGitStatusRunsNothingOutsideARepository(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	instance.Workspace.WorktreeRoot = t.TempDir() // no .git: git must not run
	st, ok, err := instance.gitStatus(context.Background())
	if err != nil || ok || st != (slash.GitStatus{}) {
		t.Fatalf("gitStatus = (%+v, %v, %v), want not a repository", st, ok, err)
	}
}
