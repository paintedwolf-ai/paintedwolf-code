package promotionstate

// Waiting counts who waits for a look at a chat's results.
func (m *Service) Waiting(sessionID string) (waiting int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.running[sessionID] {
		waiting += l.waiting
	}
	return waiting
}
