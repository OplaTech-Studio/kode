package lsp_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func toolsOf(t *testing.T, mgr *lsp.Manager, auth *agent.Authorizer) []tools.Tool {
	t.Helper()
	list, err := lsp.NewProvider(mgr, auth, nil).Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// The labels of the tools name what a call would do and the risk it carries.
func TestLSPToolsDescribeTheirRisk(t *testing.T) {
	t.Parallel()

	list := toolsOf(t, nil, nil)
	query, edit := list[0], list[1]
	risk, label := query.Risk(json.RawMessage(`{"action":"definition","path":"a.go","line":3,"column":4}`))
	if risk != tools.RiskReadOnly || !strings.Contains(label, "a.go:3:4") {
		t.Errorf("query Risk = %v %q", risk, label)
	}
	if _, label := query.Risk(json.RawMessage(`{"action":"diagnostics","path":"a.go"}`)); strings.Contains(label, "a.go:") {
		t.Errorf("query Risk without a position = %q", label)
	}
	risk, label = edit.Risk(json.RawMessage(`{"action":"rename","path":"a.go","line":2,"new_name":"b","title":"Tidy"}`))
	if risk != tools.RiskEditFile || !strings.Contains(label, "rename") || !strings.Contains(label, "Tidy") {
		t.Errorf("edit Risk = %v %q", risk, label)
	}
}

func lspRuleEnv(t *testing.T) (*lspTestEnv, []tools.Tool, *agent.Authorizer) {
	t.Helper()
	env := newLSPTestEnv(t, lspEnvOptions{})
	env.writeFile(t, "open.go", "package main\n")
	env.writeFile(t, "secret/k.go", "package secret\n")
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secret/"}},
		WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	return env, toolsOf(t, env.mgr, auth), auth
}

func TestLSPToolsRefuseBadArguments(t *testing.T) {
	t.Parallel()

	_, list, _ := lspRuleEnv(t)
	query, edit := list[0], list[1]
	queryDeny := query.(tools.Denier)
	editDeny := edit.(tools.Denier)

	if out := queryDeny.Deny(t.Context(), json.RawMessage(`{`)); out == nil || !out.IsError || !strings.Contains(out.Content, "invalid lsp_query arguments") {
		t.Errorf("query Deny of bad JSON = %+v", out)
	}
	if out := editDeny.Deny(t.Context(), json.RawMessage(`{`)); out == nil || !out.IsError || !strings.Contains(out.Content, "invalid lsp_edit arguments") {
		t.Errorf("edit Deny of bad JSON = %+v", out)
	}
	if out, err := query.Execute(t.Context(), json.RawMessage(`{`)); err != nil || !out.IsError || !strings.Contains(out.Content, "invalid lsp_query arguments") {
		t.Errorf("query Execute with bad JSON = %+v, %v", out, err)
	}
	if out, err := edit.Execute(t.Context(), json.RawMessage(`{"action":"rename","path":"open.go","line":1}`)); err != nil || !out.IsError {
		t.Errorf("edit Execute without new_name = %+v, %v", out, err)
	}
	if out, err := edit.Execute(t.Context(), json.RawMessage(`{`)); err != nil || !out.IsError || !strings.Contains(out.Content, "invalid lsp_edit arguments") {
		t.Errorf("edit Execute with bad JSON = %+v, %v", out, err)
	}
}

func TestLSPToolsRefuseDeniedPathsAndPlanModeEdits(t *testing.T) {
	t.Parallel()

	env, list, _ := lspRuleEnv(t)
	query, edit := list[0], list[1]
	queryDeny := query.(tools.Denier)
	editDeny := edit.(tools.Denier)

	if out := queryDeny.Deny(t.Context(), json.RawMessage(`{"action":"diagnostics","path":"secret/k.go"}`)); out == nil || !out.IsError {
		t.Errorf("query Deny of a denied file = %+v", out)
	}
	if out := queryDeny.Deny(t.Context(), json.RawMessage(`{"action":"diagnostics","path":"open.go"}`)); out != nil {
		t.Errorf("query Deny of an allowed file = %+v", out)
	}
	if out := editDeny.Deny(t.Context(), json.RawMessage(`{"action":"rename","path":"secret/k.go","line":1,"new_name":"y"}`)); out == nil || !out.IsError || !strings.Contains(out.Content, "lsp_edit failed") {
		t.Errorf("edit Deny of a denied file = %+v", out)
	}

	planAuth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "plan"},
		WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	planEdit := toolsOf(t, env.mgr, planAuth)[1].(tools.Denier)
	if out := planEdit.Deny(t.Context(), json.RawMessage(`{"action":"rename","path":"open.go","line":1,"new_name":"y"}`)); out == nil || !strings.Contains(out.Content, "blocked in plan/read-only mode") {
		t.Errorf("edit Deny in plan mode = %+v", out)
	}
}

func TestLSPToolsStopOnCanceledContext(t *testing.T) {
	t.Parallel()

	_, list, _ := lspRuleEnv(t)
	query, edit := list[0], list[1]
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if out, err := query.Execute(canceled, json.RawMessage(`{"action":"diagnostics","path":"open.go"}`)); !errors.Is(err, context.Canceled) || out.IsError || out.Content != "" {
		t.Errorf("query Execute with canceled context = %+v, %v", out, err)
	}
	if out, err := edit.Execute(canceled, json.RawMessage(`{"action":"rename","path":"open.go","line":1,"new_name":"y"}`)); !errors.Is(err, context.Canceled) || out.IsError || out.Content != "" {
		t.Errorf("edit Execute with canceled context = %+v, %v", out, err)
	}
}

// A query or edit that the caller gives up on returns the cancellation instead
// of waiting for the server's answer.
func TestLSPToolsStopWhenTheCallerGivesUp(t *testing.T) {
	t.Parallel()

	var once sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	block := func(json.RawMessage) any {
		once.Do(func() { close(started) })
		<-release
		return nil
	}
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/definition": block,
		"textDocument/rename":     block,
	}}})
	defer close(release)
	env.writeFile(t, "a.go", "package main\n\nfunc f() {}\n")
	list := toolsOf(t, env.mgr, nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := list[0].Execute(ctx, json.RawMessage(`{"action":"definition","path":"a.go","line":3,"column":6}`))
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("query Execute after cancel = %v, want context.Canceled", err)
	}

	started2 := make(chan struct{})
	var once2 sync.Once
	blockAgain := func(json.RawMessage) any {
		once2.Do(func() { close(started2) })
		<-release
		return nil
	}
	env2 := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/rename": blockAgain,
	}}})
	env2.writeFile(t, "a.go", "package main\n\nfunc f() {}\n")
	list2 := toolsOf(t, env2.mgr, nil)
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan error, 1)
	go func() {
		_, err := list2[1].Execute(ctx2, json.RawMessage(`{"action":"rename","path":"a.go","line":3,"column":6,"new_name":"g"}`))
		done2 <- err
	}()
	<-started2
	cancel2()
	if err := <-done2; !errors.Is(err, context.Canceled) {
		t.Errorf("edit Execute after cancel = %v, want context.Canceled", err)
	}
}

func TestLSPToolsOnAClosedManagerReportTheClosure(t *testing.T) {
	t.Parallel()

	env := newLSPTestEnv(t, lspEnvOptions{})
	env.writeFile(t, "a.go", "package main\n")
	if err := env.mgr.Close(); err != nil {
		t.Fatal(err)
	}
	list := toolsOf(t, env.mgr, nil)
	out, err := list[0].Execute(t.Context(), json.RawMessage(`{"action":"diagnostics","path":"a.go"}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "lsp manager is closed") {
		t.Errorf("query on a closed manager = %+v, %v", out, err)
	}
	if out, err := list[1].Execute(t.Context(), json.RawMessage(`{"action":"rename","path":"a.go","line":1,"column":1,"new_name":"y"}`)); err != nil || !out.IsError || !strings.Contains(out.Content, "lsp manager is closed") {
		t.Errorf("edit on a closed manager = %+v, %v", out, err)
	}
	if names := []string{list[0].Spec().Name, list[1].Spec().Name}; !slices.Equal(names, []string{"lsp_query", "lsp_edit"}) {
		t.Errorf("tool names = %q", names)
	}
}
