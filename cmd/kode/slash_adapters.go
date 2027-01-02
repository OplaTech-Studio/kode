package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// memoryGraphReader is the memory graph for /memory, a nil interface (not a
// typed nil) when there is none.
func (a *app) memoryGraphReader() memory.GraphReader {
	if a.MemoryGraph == nil {
		return nil
	}
	return a.MemoryGraph
}

func (a *app) memoryRepoKey(ctx context.Context) string {
	if a.RepoKeys == nil {
		return ""
	}
	return a.RepoKeys.KeyOrEmpty(ctx)
}

// memoryProject is the id of this project on a memory server, "" when unknown.
func (a *app) memoryProject(ctx context.Context) string {
	key := a.memoryRepoKey(ctx)
	if key == "" {
		return ""
	}
	return remotesync.ProjectIDForKey(key)
}

// forgetFact ends a fact that the user says is not true any more, here and on the
// memory server.
func (a *app) forgetFact(ctx context.Context, id string) error {
	if a.MemoryGraph == nil {
		return errors.New("the memory graph is off")
	}
	_, err := a.MemoryGraph.Invalidate(ctx, id, "taken back by the user")
	a.currentRemoteSync().Kick()
	return err
}

// maxFactName is how much of a text about the project names the fact made of it, in
// runes; the detail has it whole.
const maxFactName = 120

// keepFact saves a text about the project as a fact, under the name that every clone
// has: that of its git remote, or of the directory without one.
func (a *app) keepFact(ctx context.Context, relation, text string) error {
	name := ""
	if a.RepoKeys != nil {
		if origin := a.RepoKeys.OriginKey(); origin != "" {
			name = path.Base(origin)
		}
	}
	project := cmp.Or(name, remotesync.FolderName(a.Workspace.ProjectRoot), path.Base(filepath.ToSlash(a.Workspace.ProjectRoot)))
	_, err := a.MemoryGraph.UpsertFact(ctx, memory.FactInput{Subject: project, Relation: relation, Object: ui.ClipOneLine(text, maxFactName), Detail: text})
	return err
}

// shareNote saves a note about the project as a fact.
func (a *app) shareNote(ctx context.Context, note string) error {
	if a.MemoryGraph == nil {
		return errors.New("the memory graph is off")
	}
	if err := a.keepFact(ctx, "has_note", note); err != nil {
		return err
	}
	a.currentRemoteSync().Kick()
	return a.syncTrouble(ctx)
}

// syncTrouble is why facts do not reach the server at the moment, as far as is known
// without asking it, or nil.
func (a *app) syncTrouble(ctx context.Context) error {
	rs := a.currentRemoteSync()
	if !rs.Enabled() {
		return nil
	}
	err := rs.LastError()
	if err == nil {
		err = rs.CheckTrust(ctx)
		if !errors.Is(err, remotesync.ErrNoRemoteRepoKey) && !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
			return nil // facts go there, whether source code may or not
		}
	}
	return errors.New(whyNotConnected(serverHost(a.Config.Remote.URL), err))
}

// syncMemoryNow syncs while the user waits; the error is for them to read.
func (a *app) syncMemoryNow(ctx context.Context) error {
	if err := a.currentRemoteSync().SyncNow(ctx); err != nil {
		return errors.New(whyNotConnected(serverHost(a.Config.Remote.URL), err))
	}
	return nil
}

// sendMemory sends what a run has saved before the process ends: the machine of a
// CI job is thrown away with it.
func (a *app) sendMemory(ctx context.Context, status *ui.Renderer) {
	if a.Config.Remote.Mode != "sync" || a.MemoryGraph == nil {
		return
	}
	if st, err := a.MemoryGraph.Stats(ctx); err != nil || st.OutboxPending == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, doctorSyncTimeout)
	defer cancel()
	if err := a.syncMemoryNow(ctx); err != nil {
		status.Warn("memory: " + err.Error())
	}
}

// doctorSyncTimeout is how long /doctor and the end of a run wait for the memory
// server.
const doctorSyncTimeout = 10 * time.Second

func (a *app) memoryDoctorStatus(ctx context.Context) (string, error) {
	_, pinnedLines, err := a.PinnedMemory.Load()
	if err != nil {
		return "", err
	}
	syncCtx, cancel := context.WithTimeout(ctx, doctorSyncTimeout)
	defer cancel()
	if err := a.syncMemoryNow(syncCtx); err != nil {
		return "", err
	}
	var st memory.GraphStats
	if a.MemoryGraph != nil {
		st, err = a.MemoryGraph.Stats(ctx)
		if err != nil {
			return "", err
		}
	}
	remoteDesc := "on this machine only"
	if a.Config.Remote.Mode == "sync" {
		remoteDesc = fmt.Sprintf("Memory Zone at %s (%s)", httpclient.RedactURL(a.Config.Remote.URL), st.OutboxSummary())
		if rs := a.currentRemoteSync(); rs != nil {
			if err := rs.CheckTrust(ctx); err != nil {
				remoteDesc += "; this project is not on the server: " + whyNotConnected("the server", err)
			}
		}
	}
	return fmt.Sprintf("MEMORY.md %d/%d lines, %s, %s",
		pinnedLines, memory.MaxPinnedLines, st.FactsSummary(), remoteDesc), nil
}

type authorizerSlashAdapter struct {
	auth *agent.Authorizer
}

// Mode and CycleMode name the mode the way the footer does ("accept edits").
func (a authorizerSlashAdapter) Mode() string {
	if a.auth == nil {
		return modeView(agent.ModeDefault, nil).label
	}
	return modeView(a.auth.Mode(), a.auth).label
}

func (a authorizerSlashAdapter) CycleMode() string {
	if a.auth == nil {
		return modeView(agent.ModeDefault, nil).label
	}
	return modeView(a.auth.CycleMode(), a.auth).label
}

// permissionModes are the modes in shift+tab order.
var permissionModes = []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModePlan, agent.ModeBypass}

func (a authorizerSlashAdapter) Modes() []string {
	out := make([]string, len(permissionModes))
	for i, m := range permissionModes {
		out[i] = modeView(m, nil).label
	}
	return out
}

func (a authorizerSlashAdapter) ModeDoes(name string) string {
	for _, m := range permissionModes {
		if view := modeView(m, a.auth); view.label == name {
			return view.does
		}
	}
	return ""
}

func (a authorizerSlashAdapter) SetMode(name string) error {
	for _, m := range permissionModes {
		if modeView(m, nil).label == name {
			if a.auth == nil {
				return errors.New("permission controller is not initialized")
			}
			return a.auth.SetMode(m)
		}
	}
	return fmt.Errorf("unknown permission mode %q", name)
}

func (a authorizerSlashAdapter) Rules() []config.PermissionRule {
	if a.auth == nil {
		return nil
	}
	return a.auth.Rules()
}

func (a authorizerSlashAdapter) RuleFile(src config.RuleSource) string {
	if a.auth == nil {
		return ""
	}
	return a.auth.RuleFile(src)
}

func (a authorizerSlashAdapter) EditRule(src config.RuleSource, from, to config.RuleList, prefix string) error {
	if a.auth == nil {
		return errors.New("permission controller is not initialized")
	}
	return a.auth.EditRule(src, from, to, prefix)
}

func (a authorizerSlashAdapter) OutsideKinds() []string {
	if a.auth == nil {
		return nil
	}
	return a.auth.OutsideKinds()
}

func (a authorizerSlashAdapter) SandboxOff() bool { return a.auth != nil && a.auth.SandboxOff() }

func (a authorizerSlashAdapter) TakeBackOutside(kind string) { a.auth.TakeBackOutside(kind) }

func (a authorizerSlashAdapter) Domains() []config.DomainRule {
	if a.auth == nil {
		return nil
	}
	return a.auth.Domains()
}

func (a authorizerSlashAdapter) EditDomain(src config.RuleSource, from, to config.RuleList, domain string) error {
	if a.auth == nil {
		return errors.New("permission controller is not initialized")
	}
	return a.auth.EditDomain(src, from, to, domain)
}

// screenCopier is the clipboard writer of /copy and /cwd copy: the screen's OSC 52 plus
// the system clipboard, nil without a terminal.
func screenCopier(screen *ui.Screen) func(string) (bool, error) {
	if screen == nil {
		return nil
	}
	return screen.CopyText
}

// appRemoteTrust shows and revokes this checkout's remote.yaml for
// /permissions, through the syncer when memory sync runs so its prompts and
// the revocation do not interleave.
type appRemoteTrust struct {
	app *app
}

func (t appRemoteTrust) RemoteTrust() (slash.RemoteTrust, error) {
	rt, err := remotesync.LoadRemoteTrust(t.app.Workspace.ProjectStateDir)
	if err != nil {
		return slash.RemoteTrust{}, err
	}
	return slash.RemoteTrust{Key: rt.RemoteRepoKey, Server: rt.ServerURL, Trusted: rt.Trusted, Code: rt.Code}, nil
}

func (t appRemoteTrust) RevokeRemoteTrust() error {
	if rs := t.app.currentRemoteSync(); rs != nil {
		return rs.RevokeTrust()
	}
	return remotesync.RevokeRemoteTrust(t.app.Workspace.ProjectStateDir)
}
