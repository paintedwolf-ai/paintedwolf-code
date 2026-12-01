package sourcecatalog

import (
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
