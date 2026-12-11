package descriptors

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
)

func (kind Class) String() string {
	names := map[Class]string{
		Backing:   "backing",
		Scan:      "scan",
		Watch:     "watch",
		Socket:    "socket",
		Control:   "control",
		Critical:  "critical",
		Catalog:   "catalog",
		Child:     "child",
		Transient: "transient",
		Outbound:  "outbound",
		Primary:   "primary",
	}
	if name, ok := names[kind]; ok {
		return name
	}
	return "unknown"
}

// Monitor maintains the native census while the engine is idle. Its lifetime
// follows ServeApp.Run, including startup failure and explicit shutdown.
func (c *Controller) Monitor(ctx context.Context) func() {
	c.Snapshot()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(sampleInterval)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("descriptors.Controller.Monitor", sampleInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick.Wake()
				c.Snapshot()
			}
		}
	}()
	return func() { cancel(); <-done }
}
