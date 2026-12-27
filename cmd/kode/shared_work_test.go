package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// workServer has one conversation, of another machine.
func workServer(t *testing.T, id string, history []llm.Message) *httptest.Server {
	t.Helper()
	content, err := memory.PackWork(memory.SharedSession{Root: "/their/shop", History: history})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/work/session/"+id) {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "session", "id": id, "meta": map[string]any{}, "content": content})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestASessionOfAnotherMachineIsResumedHere(t *testing.T) {
	t.Setenv("KODE_REMOTE_API_KEY", "mz-key")
	ctx, id := t.Context(), memory.NewUUIDv7()
	srv := workServer(t, id, []llm.Message{{Role: llm.RoleUser, Content: "fix /their/shop/login.go"}, {Role: llm.RoleAssistant, Content: "done"}})
	a := newMemoryTestApp(t, "remote:\n  mode: sync\n  url: "+srv.URL+"\n")
	setOrigin(t, a, "https://github.com/example/shop.git")
	if err := a.attachTools(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	session := sessionWithHistory(t, a, nil)
	r := &appSessionResumer{app: a, session: session, active: newActiveSession()}
	if got := a.leftElsewhere(ctx); got != "" {
		t.Errorf("nothing was left, and it says %q", got)
	}
	if _, err := a.Work.WorkSeen(ctx, "here"); err != nil {
		t.Fatal(err)
	}
	if err := a.Work.ApplyWork(ctx, 1, []memory.WorkItem{{
		Kind: memory.WorkSession, ID: id, Title: "Sửa đăng nhập", UpdatedAt: time.Now(),
		Meta: memory.WorkMeta{Machine: "studio", Branch: "fix/login", Changed: 2, Messages: 2},
	}}); err != nil {
		t.Fatal(err)
	}

	if got := a.leftElsewhere(ctx); !strings.HasPrefix(got, `on studio just now: "Sửa đăng nhập" · /resume`) {
		t.Errorf("the notice at the start is %q", got)
	}
	if list, err := r.List(ctx); err != nil || len(list) != 1 || list[0].From != "studio" {
		t.Fatalf("/resume lists %+v, %v", list, err)
	}
	if found, err := r.Search(ctx, "dang nhap"); err != nil || len(found) != 1 || found[0].From != "studio" {
		t.Errorf("/resume dang nhap finds %+v, %v", found, err)
	}
	if err := r.Remove(ctx, id); err == nil || !strings.Contains(err.Error(), "studio") {
		t.Errorf("it was deleted from here: %v", err)
	}
	notice, err := r.Resume(ctx, memory.ShortSessionID(id))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(notice, "went on from studio: 2 files there were not committed, so they are not here") {
		t.Errorf("notice %q", notice)
	}
	hist := session.History()
	if len(hist) != 3 || hist[0].Content != "fix "+a.Workspace.WorktreeRoot+"/login.go" || !strings.Contains(hist[2].Content, "2 files there were not committed") {
		t.Errorf("the conversation is %+v", hist)
	}
	if mine := r.active.currentID(); mine == id {
		t.Error("this machine writes to the session of the other")
	}
	if list, err := r.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("/resume still lists %+v, %v", list, err)
	}
}

// "For every repository" is asked once, and is kept for the server it was said about.
func TestSharingEveryRepositoryIsAskedOnce(t *testing.T) {
	t.Parallel()
	ap := &fakeRemoteApprover{trust: true, everywhere: true}
	all, notices := false, []string{}
	r := remoteConfirmerAdapter{
		approver: ap, notify: func(s string) { notices = append(notices, s) },
		everywhere: func() bool { return all }, shareAll: func() error { all = true; return nil },
	}
	req := remotesync.CodeUploadRequest{RemoteURL: "https://mz.example/x"}
	if r.ShareUnasked(req.RemoteURL) {
		t.Error("shared before anybody said so")
	}
	for range 2 {
		if ok, err := r.ConfirmCodeUpload(t.Context(), req); err != nil || !ok {
			t.Fatalf("%v, %v", ok, err)
		}
	}
	if len(ap.codePrompts) != 1 || !all || !r.ShareUnasked(req.RemoteURL) {
		t.Errorf("asked %d times, for all %v", len(ap.codePrompts), all)
	}
	if len(notices) != 2 || !strings.Contains(notices[1], "mz.example") {
		t.Errorf("notices %q", notices)
	}
}

// A conversation that is open learns with the next message what the user said on another
// machine, once.
func TestAnOpenConversationHearsOfNewWishes(t *testing.T) {
	t.Parallel()
	var w wishNews
	if got := w.take(); got != "" {
		t.Errorf("no news is %q", got)
	}
	w.add([]string{"- short answers"}, nil)
	w.add(nil, []string{"- commit in English"})
	got := w.take()
	for _, want := range []string{"from now on", "- short answers", "took this back", "- commit in English"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if again := w.take(); again != "" {
		t.Errorf("told twice: %q", again)
	}
}
