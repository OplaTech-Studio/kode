package browser

func (m *Manager) subscribeLoad() chan struct{} {
	ch := make(chan struct{}, 1)
	m.stateMu.Lock()
	m.loadWaiters = append(m.loadWaiters, ch)
	m.stateMu.Unlock()
	return ch
}

func (m *Manager) notifyLoad() {
	m.stateMu.Lock()
	waiters := m.loadWaiters
	m.loadWaiters = nil
	m.stateMu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
