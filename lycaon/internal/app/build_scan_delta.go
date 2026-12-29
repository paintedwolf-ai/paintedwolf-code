package app

import (
	"context"

	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireScanDeltaAttribution() error {
	b.scanning.Runner.OnDeltaAttribution = func(ctx context.Context, completed api.CodeScan, delta scanexecution.DeltaAttribution) {
		if completed.TargetKind == api.ScanTargetPaths {
			b.sessions.Manager.Coordinator.Scans.DeltaAttribution(ctx, completed, coordinatorcontrol.ScanDeltaGroups{
				IntroducedByEdits: delta.IntroducedByEdits,
				NewlyRecorded:     delta.NewlyRecorded,
				FixedByEdits:      delta.FixedByEdits,
				Cleared:           delta.Cleared,
			})
		}
	}
	return nil
}
