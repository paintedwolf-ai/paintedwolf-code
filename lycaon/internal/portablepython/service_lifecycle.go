package portablepython

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// serviceLifecycle serializes ExecuteTool admission against Service.Close,
// cancels active invocations before draining, and coordinates concurrent Close
// callers on one shared completion barrier and error result.
type serviceLifecycle struct {
	mu          sync.Mutex
	closing     bool
	closeDone   chan struct{}
	closeErr    error
	nextExecSeq uint64
	activeExecs map[uint64]context.CancelFunc
	inFlightWG  sync.WaitGroup
}

func (l *serviceLifecycle) admit(parentCtx context.Context) (context.Context, func(), error) {
	l.mu.Lock()
	if l.closing {
		l.mu.Unlock()
		return nil, nil, pythonruntime.ErrRuntimeClosed
	}
	execCtx, cancel := context.WithCancel(parentCtx)
	l.nextExecSeq++
	seq := l.nextExecSeq
	if l.activeExecs == nil {
		l.activeExecs = make(map[uint64]context.CancelFunc)
	}
	l.activeExecs[seq] = cancel
	l.inFlightWG.Add(1)
	l.mu.Unlock()

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			cancel()
			l.mu.Lock()
			delete(l.activeExecs, seq)
			l.mu.Unlock()
			l.inFlightWG.Done()
		})
	}
	return execCtx, release, nil
}

func (l *serviceLifecycle) beginClose() ([]context.CancelFunc, <-chan struct{}, bool) {
	l.mu.Lock()
	if l.closing {
		done := l.closeDone
		l.mu.Unlock()
		return nil, done, false
	}
	l.closing = true
	done := make(chan struct{})
	l.closeDone = done
	cancels := make([]context.CancelFunc, 0, len(l.activeExecs))
	for _, cancel := range l.activeExecs {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	l.mu.Unlock()
	return cancels, done, true
}

func (l *serviceLifecycle) waitInFlight() {
	l.inFlightWG.Wait()
}

func (l *serviceLifecycle) finishClose(err error) {
	l.closeErr = err
	close(l.closeDone)
}

func (l *serviceLifecycle) result() error {
	return l.closeErr
}

// Close rejects new ExecuteTool admissions, cancels active invocations, stops
// supervised preview listeners, closes the underlying runtime, drains every
// admitted invocation through cleanup and finalization, and removes owned
// scratch state last. Concurrent and repeat callers wait for shutdown to finish
// and observe the same error.
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cancels, done, owner := s.lifecycle.beginClose()
	if !owner {
		<-done
		return s.lifecycle.result()
	}

	var closeErr error
	defer func() {
		s.lifecycle.finishClose(closeErr)
	}()

	for _, cancel := range cancels {
		cancel()
	}

	for _, pl := range s.closeAndDrainPreviews() {
		_ = pl.Stop(ctx)
	}

	var runtimeErr error
	if s.runtime != nil {
		runtimeErr = s.runtime.Close(ctx)
	}

	s.lifecycle.waitInFlight()

	for _, pl := range s.closeAndDrainPreviews() {
		_ = pl.Stop(ctx)
	}

	var scratchErr error
	if s.ownedScratch != "" {
		scratchErr = os.RemoveAll(s.ownedScratch)
	}

	closeErr = errors.Join(runtimeErr, scratchErr)
	return closeErr
}

func (s *Service) registerPreview(ctx context.Context, pl *pythonadmission.PreviewListener) error {
	rec := pl.Record()
	s.previewMu.Lock()
	if s.previewsClosed {
		s.previewMu.Unlock()
		_ = pl.Stop(context.WithoutCancel(ctx))
		return pythonruntime.ErrRuntimeClosed
	}
	if s.activePreviews == nil {
		s.activePreviews = make(map[string]*pythonadmission.PreviewListener)
	}
	s.activePreviews[rec.JobID] = pl
	s.previewMu.Unlock()
	return nil
}

func (s *Service) closeAndDrainPreviews() []*pythonadmission.PreviewListener {
	s.previewMu.Lock()
	s.previewsClosed = true
	previews := make([]*pythonadmission.PreviewListener, 0, len(s.activePreviews))
	for id, pl := range s.activePreviews {
		previews = append(previews, pl)
		delete(s.activePreviews, id)
	}
	s.previewMu.Unlock()
	return previews
}
