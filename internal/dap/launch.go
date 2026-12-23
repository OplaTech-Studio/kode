package dap

import (
	"context"
	"fmt"
)

// configure brings a fresh adapter connection to the point where its target
// runs: initialize, the launch or attach request, the breakpoints and
// configurationDone. It returns the watermark for WaitStateSince. startCtx ends
// with the time a launch may take.
func (m *Manager) configure(ctx, startCtx context.Context, client *Client, spec AdapterSpec, request string, args map[string]any) (uint64, error) {
	initCtx, cancelInit := context.WithTimeout(ctx, m.callWait)
	defer cancelInit()
	if err := client.Initialize(initCtx, spec.AdapterID); err != nil {
		return 0, err
	}

	sinceSeq := client.MarkRunning()
	reply, cleanup, err := client.AsyncCall(startCtx, request, args)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	early, err := client.WaitInitialized(startCtx, reply)
	if err != nil {
		return 0, err
	}
	if err := m.sendAll(ctx, client); err != nil {
		return 0, err
	}
	doneCtx, cancelDone := context.WithTimeout(ctx, m.callWait)
	defer cancelDone()
	if err := client.ConfigurationDone(doneCtx); err != nil {
		return 0, err
	}
	if early != nil {
		return sinceSeq, nil
	}
	select {
	case rep := <-reply:
		return sinceSeq, rep.err
	case <-startCtx.Done():
		return 0, fmt.Errorf("%s did not finish %s within %s", spec.Name, request, m.launchWait)
	}
}
