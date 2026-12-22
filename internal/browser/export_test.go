package browser

import "time"

// SetTimeouts shortens the load and call limits of a test's manager.
func SetTimeouts(m *Manager, load, call time.Duration) {
	m.opts.LoadTimeout, m.opts.CallTimeout = load, call
}
