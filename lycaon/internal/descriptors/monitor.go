package descriptors

import (
	"context"
	"time"
)

func (kind Class) String() string {
	names := [classCount]string{"backing", "scan", "watch", "socket", "control", "critical", "catalog", "child", "transient", "outbound", "primary"}
	index := int(kind)
	if index >= len(names) {
		return "unknown"
	}
	return names[index]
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
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.Snapshot()
			}
		}
	}()
	return func() { cancel(); <-done }
}
