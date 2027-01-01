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
	d := debugReport{r: r, st: st}
	d.writeStatus()
	d.writeAdapters()
	d.writeTarget()
	d.writePaused()
	d.writeBreakpoints()
	if st.Active {
		d.b.WriteString("\nuse /debug stop to end the session")
	}
	return d.b.String()
}

// debugReport writes the lines of the /debug status output, one field at a
// time, each when the session has something to say of it.
type debugReport struct {
	r  *Router
	st dap.SessionStatus
	b  strings.Builder
}

// row writes one labelled field.
func (d *debugReport) row(label, value string) {
	_, _ = fmt.Fprintf(&d.b, "\n  %-13s%s", label, value)
}

// writeStatus is the state of the session, with the stop reason of a paused
// one.
func (d *debugReport) writeStatus() {
	d.b.WriteString("debugger:")
	stateLabel := strings.TrimSpace(d.st.State)
	if stateLabel == "" {
		stateLabel = "idle"
	}
	if d.st.Active && stateLabel == "paused" && strings.TrimSpace(d.st.StopReason) != "" {
		stateLabel += " (" + ui.ClipOneLine(d.st.StopReason, 80) + ")"
	}
	d.row("status", ui.TermSafe(stateLabel))
}

// writeAdapters is one row per debug adapter found.
func (d *debugReport) writeAdapters() {
	for i, adapter := range d.r.adapterRows(d.st.Adapters) {
		d.row([]string{"adapter", ""}[min(i, 1)], adapter)
	}
}

// writeTarget is what an active session debugs.
func (d *debugReport) writeTarget() {
	if !d.st.Active {
		return
	}
	targetText := strings.TrimSpace(d.st.Mode + " " + d.st.Target)
	if len(d.st.Args) > 0 {
		targetText += " " + strings.Join(d.st.Args, " ")
	}
	d.row("target", ui.ClipOneLine(targetText, 120))
}

// writePaused is where a paused session stands and what its locals hold.
func (d *debugReport) writePaused() {
	if !d.st.Active || d.st.State != "paused" {
		return
	}
	d.writeLocation()
	d.writeLocals()
}

// writeLocation is the stop location of a paused session, with the function
// that holds it when it is known.
func (d *debugReport) writeLocation() {
	loc := ui.ClipOneLine(d.st.StopLocation, 120)
	fn := ui.ClipOneLine(d.st.StopFunction, 120)
	switch {
	case loc != "" && fn != "":
		d.row("location", loc+" · "+fn)
	case loc != "":
		d.row("location", loc)
	case fn != "":
		d.row("location", fn)
	}
}

// writeLocals lists the local variables of a paused session, or says it has
// none.
func (d *debugReport) writeLocals() {
	if len(d.st.Locals) == 0 {
		d.row("locals", "(none)")
		return
	}
	d.b.WriteString("\n  locals:")
	for _, v := range d.st.Locals {
		name := ui.ClipOneLine(v.Name, 64)
		val := ui.ClipOneLine(v.Value, 140)
		if typ := ui.ClipOneLine(v.Type, 64); typ != "" {
			_, _ = fmt.Fprintf(&d.b, "\n    %s (%s) = %s", name, typ, val)
		} else {
			_, _ = fmt.Fprintf(&d.b, "\n    %s = %s", name, val)
		}
	}
}

// writeBreakpoints lists the breakpoints, marked verified or queued.
func (d *debugReport) writeBreakpoints() {
	if len(d.st.Breakpoints) == 0 {
		d.row("breakpoints", "none")
		return
	}
	_, _ = fmt.Fprintf(&d.b, "\n  breakpoints (%d):", len(d.st.Breakpoints))
	for _, bp := range d.st.Breakpoints {
		badge := "queued"
		if bp.Verified {
			badge = "verified"
		}
		_, _ = fmt.Fprintf(&d.b, "\n    [%s] %s", badge, ui.ClipOneLine(bp.String(), 240))
	}
}

func (r *Router) adapterRows(adapters []dap.AdapterInfo) []string {
	rows := make([]string, len(adapters))
	for i, adapter := range adapters {
		where := "not found in PATH"
		if adapter.Path != "" {
			where = r.shortPath(adapter.Path)
		}
		rows[i] = fmt.Sprintf("%s (%s)", ui.TermSafe(adapter.Name), where)
	}
	return rows
}
