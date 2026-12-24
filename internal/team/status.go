package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Board is the task board in lines.
func (c *Crew) Board(ctx context.Context) (string, error) {
	tasks, err := c.store.Tasks(ctx, c.run.ID)
	if err != nil {
		return "", err
	}
	if len(tasks) == 0 {
		return "no tasks yet", nil
	}
	var b strings.Builder
	for _, t := range tasks {
		fmt.Fprintf(&b, "%d. %s [%s", t.ID, t.Title, t.State)
		if t.Owner != "" {
			b.WriteString(", " + t.Owner)
		}
		if t.State == TaskPending && len(t.DependsOn) > 0 {
			b.WriteString(", waits for " + waitsFor(t))
		}
		b.WriteString("]")
		if t.Note != "" {
			b.WriteString(" " + ui.ClipOneLine(t.Note, 160))
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// Status is the state of the team in lines: members, board and what was used.
func (c *Crew) Status(ctx context.Context) (string, error) {
	members, err := c.store.Members(ctx, c.run.ID)
	if err != nil {
		return "", err
	}
	board, err := c.Board(ctx)
	if err != nil {
		return "", err
	}
	used, err := c.store.Used(ctx, c.run.ID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, m := range members {
		fmt.Fprintf(&b, "%s [%s] %s", m.Name, m.State, usageLine(m.Usage))
		if m.Detail != "" {
			b.WriteString(" · " + ui.ClipOneLine(m.Detail, 160))
		}
		b.WriteString("\n")
	}
	if len(members) == 0 {
		b.WriteString("no members yet\n")
	}
	fmt.Fprintf(&b, "\n%s\n\nall together, with the lead: %s%s", board, usageLine(used), c.limitsLine())
	return b.String(), nil
}

func usageLine(u Usage) string {
	line := fmt.Sprintf("%s in (%s cached), %s out", ui.FormatTokens(u.InputTokens), ui.FormatTokens(u.CachedTokens), ui.FormatTokens(u.OutputTokens))
	if u.CostUSD > 0 {
		line += fmt.Sprintf(", $%.4f", u.CostUSD)
	}
	return line
}

func (c *Crew) limitsLine() string {
	l := c.run.Limits
	var parts []string
	if l.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", l.CostUSD))
	}
	if l.InputTokens > 0 {
		parts = append(parts, ui.FormatTokens(l.InputTokens)+" input tokens")
	}
	if l.Minutes > 0 {
		parts = append(parts, fmt.Sprintf("%d minutes", l.Minutes))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; the team ends at " + strings.Join(parts, ", ")
}
