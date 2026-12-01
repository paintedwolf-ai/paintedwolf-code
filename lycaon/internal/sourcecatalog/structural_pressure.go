package sourcecatalog

import (
	"context"
	"errors"
	"sync"
)

// Only a committed publication or retiring a durable reader/root marks a new
// opportunity. Rolling back the failed candidate cannot wake its own retry.
var structuralProgress struct {
	sync.Mutex
	changed chan struct{}
}

func structuralOpportunity() <-chan struct{} {
	structuralProgress.Lock()
	defer structuralProgress.Unlock()
	if structuralProgress.changed == nil {
		structuralProgress.changed = make(chan struct{})
	}
	return structuralProgress.changed
}

func noteStructuralProgress() {
	structuralProgress.Lock()
	defer structuralProgress.Unlock()
	if structuralProgress.changed != nil {
		close(structuralProgress.changed)
		structuralProgress.changed = nil
	}
}

func capacityOpportunity(err error, before <-chan struct{}) <-chan struct{} {
	var pressure *structuralPressure
	if errors.As(err, &pressure) && pressure.intrinsic() {
		return nil
	}
	return before
}

// An admitted replacement owns copy capacity even when ordinary writers
// cannot grow. Trigger one repair of this exact head outside their lifetime.
func (s *indexStore) requestPressureCompaction(ctx context.Context) {
	s.mu.Lock()
	g := s.structure
	if g == nil || g.id == 0 || s.pins.drained || s.pressureGeneration == g.id || len(g.segments) < 2 && g.compactionDebtBytes == 0 {
		s.mu.Unlock()
		return
	}
	s.pressureGeneration = g.id
	s.mu.Unlock()
	s.checkpoint.schedule(ctx, s.checkpointStructure, true)
}
