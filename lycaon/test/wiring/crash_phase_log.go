package wiring

import (
	"fmt"
	"os"
	"time"
)

var crashPhaseActive bool

func logCrashPhase(phase string, start time.Time) {
	if crashPhaseActive {
		fmt.Fprintf(os.Stderr, "TE02_PHASE %s=%s\n", phase, time.Since(start))
	}
}
