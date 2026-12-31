//go:build darwin || linux

package processes

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
)

// StartEgress keeps the broker ready for Linux launches whose capability probe recovers after boot.
func (b *Runtime) StartEgress(dataDir string) error {
	addrs, err := confine.StartEgressBroker(dataDir, nil)
	if err != nil {
		return fmt.Errorf("egress broker: %w", err)
	}
	b.resources.Track("egress-broker", 55, func(context.Context) error { return confine.StopEgressBroker() })
	b.logger.Info("egress broker", "http", addrs.HTTP, "socks", addrs.SOCKS)
	return nil
}

func (b *Runtime) StartRefusalWatch(ctx context.Context, dataDir string) error {
	confine.StartRefusalWatch(ctx, dataDir, confine.ProcessCustody{Track: exec.TrackProcess, End: exec.EndRecorded})
	b.resources.Track("refusal-watch", 55, func(context.Context) error { confine.StopRefusalWatch(); return nil })
	return nil
}
