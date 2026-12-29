package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	bashesListTailLines   = 4
	bashesDetailTailLines = 20
)

// BackgroundProcessInfo summarizes one session background process, or a task
// that runs in the background, for /bashes.
type BackgroundProcessInfo struct {
	ID        string
	Command   string
	Running   bool
	Outcome   string // how a task ended; a process has the fields below
	ExitCode  int
	Killed    bool
	TimedOut  bool
	StartedAt time.Time
	EndedAt   time.Time
	Tail      string
	Dropped   int64
}

// BackgroundController inspects and terminates session background processes (/bashes).
type BackgroundController interface {
	ListBackground() []BackgroundProcessInfo
	GetBackground(id string) (BackgroundProcessInfo, bool)
	KillBackground(ctx context.Context, id string) (BackgroundProcessInfo, error)
}

var killPickKeys = []ui.PickKey{{Key: 'k', Label: "kill"}}

func (r *Router) handleBashes(ctx context.Context, args string) (string, error) {
	if r.opts.Background == nil {
		return "background process manager is not initialized", nil
	}

	fields := strings.Fields(args)
	switch {
	case len(fields) == 0:
		list := r.opts.Background.ListBackground()
		if len(list) == 0 {
			return "no background processes", nil
		}
		if r.canPick() {
			return r.pickBashes(ctx, list)
		}
		return formatBashesList(list, time.Now()), nil

	case len(fields) == 1 && strings.EqualFold(fields[0], "list"):
		list := r.opts.Background.ListBackground()
		if len(list) == 0 {
			return "no background processes", nil
		}
		return formatBashesList(list, time.Now()), nil

	case len(fields) == 2 && (strings.EqualFold(fields[0], "kill") || strings.EqualFold(fields[0], "stop")):
		return r.killBashByID(ctx, fields[1])

	case len(fields) == 1 && !strings.EqualFold(fields[0], "kill") && !strings.EqualFold(fields[0], "stop"):
		info, ok := r.opts.Background.GetBackground(fields[0])
		if !ok {
			return "", fmt.Errorf("unknown background process %q (/bashes lists them)", ui.TermSafe(fields[0]))
		}
		return formatBashDetail(info, time.Now()), nil

	default:
		return "", errors.New("usage: /bashes [id|list|kill <id>]")
	}
}

// handleTasks shows what kode has to do, and what it left running beside that.
func (r *Router) handleTasks(_ context.Context, args string) (string, error) {
	if r.opts.Tasks == nil {
		return "", errors.New("not available in this session")
	}
	if strings.TrimSpace(args) != "" {
		return "", errors.New("usage: /tasks (/bashes <id> shows one background process)")
	}
	text := r.opts.Tasks()
	if r.opts.Background == nil {
		return text, nil
	}
	running := slices.DeleteFunc(r.opts.Background.ListBackground(), func(p BackgroundProcessInfo) bool { return !p.Running })
	if len(running) == 0 {
		return text + "\nnothing runs in the background", nil
	}
	return text + "\n\n" + formatBashesList(running, time.Now()), nil
}

func (r *Router) killBashByID(ctx context.Context, id string) (string, error) {
	before, ok := r.opts.Background.GetBackground(id)
	if !ok {
		return "", fmt.Errorf("unknown background process %q (/bashes lists them)", ui.TermSafe(id))
	}
	after, err := r.opts.Background.KillBackground(ctx, id)
	if err != nil {
		return "", err
	}
	cmd := oneLineSafe(after.Command, 80)
	if !before.Running {
		return fmt.Sprintf("%s had already finished (%s · %s)", ui.TermSafe(after.ID), bashStatusBadge(after), cmd), nil
	}
	return fmt.Sprintf("killed %s (%s)", ui.TermSafe(after.ID), cmd), nil
}

func (r *Router) pickBashes(ctx context.Context, list []BackgroundProcessInfo) (string, error) {
	now := time.Now()
	runningCount := 0
	items := make([]ui.PickItem, len(list))
	for i, p := range list {
		if p.Running {
			runningCount++
		}
		detail := fmt.Sprintf("%-5s %-9s %s", ui.TermSafe(p.ID), bashStatusBadge(p), formatBashDuration(p, now))
		note := lastNonEmptyTailLine(p.Tail, 60)
		item := ui.PickItem{
			Detail: detail,
			Label:  oneLineSafe(p.Command, 44), // what it printed stands beside it, enter shows all
			Note:   note,
		}
		if p.Running {
			item.Keys = killPickKeys
		}
		items[i] = item
	}

	title := "Background processes"
	if runningCount > 0 {
		title = fmt.Sprintf("Background processes (%d running)", runningCount)
	}
	idx, key, ok, err := r.pickKey(ctx, title, items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	chosen := list[idx]
	if key == 'k' {
		return r.killBashByID(ctx, chosen.ID)
	}
	if refreshed, exists := r.opts.Background.GetBackground(chosen.ID); exists {
		chosen = refreshed
	}
	return formatBashDetail(chosen, time.Now()), nil
}

func formatBashesList(list []BackgroundProcessInfo, now time.Time) string {
	runningCount := 0
	for _, p := range list {
		if p.Running {
			runningCount++
		}
	}
	var b strings.Builder
	if runningCount > 0 {
		_, _ = fmt.Fprintf(&b, "background processes (%d running):", runningCount)
	} else {
		b.WriteString("background processes (0 running):")
	}
	for _, p := range list {
		_, _ = fmt.Fprintf(&b, "\n  [%s] %s · %s · %s",
			bashStatusBadge(p),
			ui.TermSafe(p.ID),
			formatBashDuration(p, now),
			oneLineSafe(p.Command, 100),
		)
		tail := tailLines(p.Tail, bashesListTailLines)
		if len(tail) == 0 {
			b.WriteString("\n    (no output)")
		} else {
			for _, ln := range tail {
				b.WriteString("\n    " + oneLineSafe(ln, 120))
			}
		}
	}
	if runningCount > 0 {
		b.WriteString("\nuse /bashes <id> to inspect output or /bashes kill <id> to stop a process")
	} else {
		b.WriteString("\nuse /bashes <id> to inspect output")
	}
	return b.String()
}

func formatBashDetail(p BackgroundProcessInfo, now time.Time) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "%s · %s · %s\n  command: %s",
		ui.TermSafe(p.ID),
		bashStatusBadge(p),
		formatBashDuration(p, now),
		oneLineSafe(p.Command, 200),
	)
	if p.Dropped > 0 {
		_, _ = fmt.Fprintf(&b, "\n  [older output omitted: %d bytes]", p.Dropped)
	}
	lines := tailLines(p.Tail, bashesDetailTailLines)
	if len(lines) == 0 {
		b.WriteString("\n  output: (no output)")
	} else {
		b.WriteString("\n  output tail:")
		for _, ln := range lines {
			b.WriteString("\n    " + ui.TermSafe(ln))
		}
	}
	if p.Running {
		_, _ = fmt.Fprintf(&b, "\n(/bashes kill %s stops this process)", ui.TermSafe(p.ID))
	}
	return b.String()
}

func bashStatusBadge(p BackgroundProcessInfo) string {
	switch {
	case p.Running:
		return "running"
	case p.Outcome != "":
		return p.Outcome
	case p.Killed:
		return "killed"
	case p.TimedOut:
		return "timed out"
	default:
		return fmt.Sprintf("exit %d", p.ExitCode)
	}
}

func formatBashDuration(p BackgroundProcessInfo, now time.Time) string {
	if p.StartedAt.IsZero() {
		return "0s"
	}
	end := now
	if !p.Running && !p.EndedAt.IsZero() {
		end = p.EndedAt
	}
	d := max(time.Duration(0), end.Sub(p.StartedAt))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
	case d < time.Hour:
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm%02ds", m, s)
	default:
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		return fmt.Sprintf("%dh%02dm", h, m)
	}
}

func tailLines(raw string, limit int) []string {
	norm := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if strings.TrimSpace(norm) == "" {
		return nil
	}
	lines := strings.Split(norm, "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

func lastNonEmptyTailLine(raw string, maxRunes int) string {
	lines := tailLines(raw, 8)
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return oneLineSafe(trimmed, maxRunes)
		}
	}
	return ""
}

func oneLineSafe(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	safe := ui.TermSafe(collapsed)
	if maxRunes > 0 {
		if r := []rune(safe); len(r) > maxRunes {
			return string(r[:maxRunes-1]) + "…"
		}
	}
	return safe
}
