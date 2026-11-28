package commands

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

type refusalPhaseSample struct {
	Count    int
	Duration time.Duration
}

var refusalPhaseCells sync.Map

func refusalPhase(t *testing.T, phase string) func() {
	t.Helper()
	start := time.Now()
	raw, existing := refusalPhaseCells.LoadOrStore(t, map[string]refusalPhaseSample{})
	cell := raw.(map[string]refusalPhaseSample)
	if !existing {
		t.Cleanup(func() {
			refusalPhaseCells.Delete(t)
			snapshot, err := json.Marshal(cell)
			if err != nil {
				t.Errorf("encode phase sample: %v", err)
				return
			}
			t.Logf("te01 phases %s", snapshot)
		})
	}
	return func() {
		sample := cell[phase]
		sample.Count++
		sample.Duration += time.Since(start)
		cell[phase] = sample
	}
}
