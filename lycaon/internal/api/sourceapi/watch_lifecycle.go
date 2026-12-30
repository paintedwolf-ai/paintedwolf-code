package sourceapi

import "context"

// Stop releases project routing before its host stores are shut down.
func (s *Watch) Stop(ctx context.Context) {
	if s == nil {
		return
	}
	s.clearAllWatchCoverage()
	s.watchBindingMu.Lock()
	s.watchStopped = nil
	s.watchLifecycleEpoch = nil
	s.watchBindingMu.Unlock()
	s.watchWork.Stop()
	s.stopAllProjectWatchWork()
	s.watches.Stop(ctx)
}

// Wait joins watch installation and copied observer delivery before store release.
func (s *Watch) Wait(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if err := s.watchWork.Wait(ctx); err != nil {
		return err
	}
	return s.watches.Wait(ctx)
}

// Epoch increases whenever watch installation or change-batch work is admitted.
func (s *Watch) Epoch() uint64 {
	if s == nil {
		return 0
	}
	return s.watchWork.Epoch() + s.watches.Epoch()
}

// Busy reports whether any watch installation or change-batch work is active.
func (s *Watch) Busy() bool {
	if s == nil {
		return false
	}
	return s.watchWork.Busy() || s.watches.Busy()
}
