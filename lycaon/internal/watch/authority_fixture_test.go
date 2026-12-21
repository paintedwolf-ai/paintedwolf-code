package watch

// setTestAuthority replaces the store's checker so a test can revoke or
// restore authority mid-scenario.
func setTestAuthority(s *Store, authority AuthorityChecker) {
	s.mu.Lock()
	s.authority = authority
	s.mu.Unlock()
}
