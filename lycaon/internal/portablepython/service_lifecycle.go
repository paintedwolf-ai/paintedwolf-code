package portablepython

import (
	"context"
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (s *Service) admit(ctx context.Context) (context.Context, func(), error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closing {
		return nil, nil, pythonruntime.ErrRuntimeClosed
	}
	if s.activeCalls == nil {
		s.activeCalls = make(map[uint64]context.CancelFunc)
	}
	ctx, cancel := context.WithCancel(ctx)
	s.nextCall++
	id := s.nextCall
	s.activeCalls[id] = cancel
	s.inFlight.Add(1)
	return ctx, func() {
		cancel()
		s.lifecycleMu.Lock()
		delete(s.activeCalls, id)
		s.lifecycleMu.Unlock()
		s.inFlight.Done()
	}, nil
}

// Close drains guest execution, receipt publication and preview stops before removing scratch.
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.lifecycleMu.Lock()
		s.closing = true
		calls, previews := s.activeCalls, s.activePreviews
		s.activeCalls, s.activePreviews = nil, nil
		s.lifecycleMu.Unlock()

		for _, cancel := range calls {
			cancel()
		}
		for _, preview := range previews {
			s.closeErr = errors.Join(s.closeErr, preview.Stop(ctx))
		}
		if s.runtime != nil {
			s.closeErr = errors.Join(s.closeErr, s.runtime.Close(ctx))
		}
		s.inFlight.Wait()
		if s.ownedScratch != "" {
			s.closeErr = errors.Join(s.closeErr, os.RemoveAll(s.ownedScratch))
		}
	})
	return s.closeErr
}
