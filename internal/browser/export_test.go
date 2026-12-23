package browser

import (
	"context"
	"maps"
	"slices"
	"time"
)

// SetTimeouts shortens the load and call limits of a test's manager.
func SetTimeouts(m *Manager, load, call time.Duration) {
	m.opts.LoadTimeout, m.opts.CallTimeout = load, call
}

// SetNotifyApproval runs fn where the user's Notification hooks run.
func SetNotifyApproval(m *Manager, fn func(context.Context, string)) {
	m.opts.NotifyApproval = fn
}

// PageActions returns the names browser_act knows, sorted.
func PageActions() []string { return slices.Sorted(maps.Keys(pageActions)) }
