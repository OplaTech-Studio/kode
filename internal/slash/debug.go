package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// DebugController inspects or stops the workspace DAP debugger session (/debug).
type DebugController interface {
	Status() dap.SessionStatus
	Stop(ctx context.Context) (bool, error)
}

func (r *Router) handleDebug(ctx context.Context, args string) (string, error) {
	if r.opts.Debug == nil {
		return "debugger manager is not initialized", nil
	}

	trimmed := strings.TrimSpace(args)
	switch {
	case trimmed == "" || strings.EqualFold(trimmed, "status"):
		return r.formatDebugStatus(r.opts.Debug.Status()), nil

	case strings.EqualFold(trimmed, "stop"):
		stopped, err := r.opts.Debug.Stop(ctx)
		if err != nil {
			return "", err
		}
		if !stopped {
			return "no active debug session", nil
		}
		return "debug session stopped", nil

	default:
		return "", errors.New("usage: /debug [status|stop]")
	}
}

func (r *Router) formatDebugStatus(st dap.SessionStatus) string {
	var b strings.Builder
	b.WriteString("debugger:")
	row := func(label, value string) {
		_, _ = fmt.Fprintf(&b, "\n  %-13s%s", label, value)
	}

	stateLabel := strings.TrimSpace(st.State)
	if stateLabel == "" {
		stateLabel = "idle"
	}
	if st.Active && stateLabel == "paused" && strings.TrimSpace(st.StopReason) != "" {
		stateLabel += " (" + oneLineSafe(st.StopReason, 80) + ")"
	}
	row("status", ui.TermSafe(stateLabel))

	adapterName := cmpFirst(strings.TrimSpace(st.Adapter), "dlv")
	switch {
	case strings.TrimSpace(st.AdapterPath) != "":
		row("adapter", fmt.Sprintf("%s (%s)", ui.TermSafe(adapterName), r.shortPath(st.AdapterPath)))
	case st.Installed:
		row("adapter", ui.TermSafe(adapterName))
	default:
		row("adapter", fmt.Sprintf("%s (not found in PATH)", ui.TermSafe(adapterName)))
	}

	if st.Active {
		targetText := strings.TrimSpace(st.Mode + " " + st.Target)
		if len(st.Args) > 0 {
			targetText += " " + strings.Join(st.Args, " ")
		}
		row("target", oneLineSafe(targetText, 120))
	}

	if st.Active && st.State == "paused" {
		loc := oneLineSafe(st.StopLocation, 120)
		fn := oneLineSafe(st.StopFunction, 120)
		switch {
		case loc != "" && fn != "":
			row("location", loc+" · "+fn)
		case loc != "":
			row("location", loc)
		case fn != "":
			row("location", fn)
		}

		if len(st.Locals) == 0 {
			row("locals", "(none)")
		} else {
			b.WriteString("\n  locals:")
			for _, v := range st.Locals {
				name := oneLineSafe(v.Name, 64)
				val := oneLineSafe(v.Value, 140)
				if typ := oneLineSafe(v.Type, 64); typ != "" {
					_, _ = fmt.Fprintf(&b, "\n    %s (%s) = %s", name, typ, val)
				} else {
					_, _ = fmt.Fprintf(&b, "\n    %s = %s", name, val)
				}
			}
		}
	}

	if len(st.Breakpoints) == 0 {
		row("breakpoints", "none")
	} else {
		_, _ = fmt.Fprintf(&b, "\n  breakpoints (%d):", len(st.Breakpoints))
		for _, bp := range st.Breakpoints {
			badge := "queued"
			if bp.Verified {
				badge = "verified"
			}
			line := fmt.Sprintf("[%s] %s:%d", badge, oneLineSafe(bp.File, 100), bp.Line)
			if cond := oneLineSafe(bp.Condition, 80); cond != "" {
				line += " if " + cond
			}
			b.WriteString("\n    " + line)
		}
	}

	if st.Active {
		b.WriteString("\nuse /debug stop to end the session")
	}
	return b.String()
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
