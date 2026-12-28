package dap_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
)

func TestStopWithNoActiveSessionSaysItIsStopped(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeDefault, false)
	mgr := env.newManager(t, "")
	out, err := mgr.StopTool(t.Context())
	if err != nil || !strings.Contains(out.Content, "no active debug session") || out.Summary != "already stopped" {
		t.Errorf("StopTool with no session = %+v, %v", out, err)
	}
	stopped, err := mgr.Stop(t.Context())
	if err != nil || stopped {
		t.Errorf("Stop with no session = %v, %v; want false, nil", stopped, err)
	}
	var nilMgr *dap.Manager
	stopped, err = nilMgr.Stop(t.Context())
	if err != nil || stopped {
		t.Errorf("Stop on nil = %v, %v; want false, nil", stopped, err)
	}
}
