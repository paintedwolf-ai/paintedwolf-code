package workerworkspace

// SetRestoreJoinHookForTest registers a hook invoked when a concurrent Restore
// caller joins an existing in-flight restore. Used by deterministic tests.
func (s *Service) SetRestoreJoinHookForTest(fn func()) {
	s.restoreMu.Lock()
	s.restoreJoinHook = fn
	s.restoreMu.Unlock()
}
