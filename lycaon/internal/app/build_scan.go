package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/projectcontrib"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireScan() error {
	if _, err := b.security.LoadMatcher(b.startup.ctx, b.startup.cfg.TestSecretMatcher); err != nil {
		return err
	}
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
	b.sessions.Manager.Coordinator.Scans.Wait = coordinatorcontrol.ScanWaitState{
		InFlight: func(ctx context.Context, sessionID string) bool {
			requested, qErr := b.scanning.Store.Reads.ListBySessionID(ctx, sessionID)
			if qErr != nil {
				return true
			}
			for _, requestedScan := range requested {
				if requestedScan.Status.IsActive() {
					return true
				}
			}
			owed, oErr := b.scanning.Store.FullPasses.FullPassOwedForSession(ctx, sessionID)
			return oErr != nil || owed
		},
		Requested: func(ctx context.Context, sessionID, scanID string) bool {
			requested, qErr := b.scanning.Store.Reads.ListBySessionID(ctx, sessionID)
			if qErr != nil {
				return false
			}
			for _, requestedScan := range requested {
				if requestedScan.ID == scanID {
					return true
				}
			}
			return false
		},
	}
	b.sessions.Manager.SetScanGuidance(b.scanning.Guidance)
	if b.worker.merge != nil {
		b.worker.merge.Scans = b.scanning.Cadence
	}
	if err := b.scanning.RegisterTools(b.execution.Host.Registry, b.execution.Rejections, b.settings.Service, b.workflows.Manager.Inventory); err != nil {
		return err
	}
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.execution.Host.Boundary, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}
