package promotionstate

// Waiting counts who waits for a look at a chat's results.
func (m *Service) Waiting(sessionID string) (waiting int) {
	m.looks.mu.Lock()
	defer m.looks.mu.Unlock()
	for _, l := range m.looks.running[sessionID] {
		waiting += l.waiting
	}
	return waiting
}
