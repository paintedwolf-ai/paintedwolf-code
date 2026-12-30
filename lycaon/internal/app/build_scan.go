package app

import (
	"context"

	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/tools"
)

func (b *serveBuilder) wireScan() error {
	if _, err := b.security.LoadMatcher(b.startup.ctx, b.startup.cfg.TestSecretMatcher); err != nil {
		return err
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
		Requested: func(ctx context.Context, sessionID, scanID string) (bool, error) {
			requested, qErr := b.scanning.Store.Reads.ListBySessionID(ctx, sessionID)
			if qErr != nil {
				return false, qErr
			}
			for _, requestedScan := range requested {
				if requestedScan.ID == scanID {
					return true, nil
				}
			}
			return false, nil
		},
	}
	b.sessions.Manager.SetScanGuidance(b.scanning.Guidance)
	if b.workerRuntime.Merge != nil {
		b.workerRuntime.Merge.Scans = b.scanning.Cadence
	}
	roots := scanRoots{projects: b.storage.Projects, manager: b.sessions.Manager, host: b.execution.Host}
	if b.storage.Sessions != nil {
		roots.sessions = b.storage.Sessions.Sessions
	}
	if b.scanning.Cadence != nil && b.storage.Projects != nil {
		b.scanning.Cadence.RootIdentity = roots.identity
		b.scanning.Cadence.RootVisible = roots.visible
		if b.scanning.Obligation != nil {
			b.scanning.Obligation.ProjectRoots = roots.projectPaths
			b.scanning.Obligation.ReconcileProofs = b.scanning.Cadence.ReconcilePassRootProofs
		}
	}
	scanProvider := &scanrecords.Provider{
		Coordinator: b.scanning.Coordinator,
		Passes:      b.scanning.Store.FullPasses,
		Accounting:  workflowAccountingAdapter{inv: b.workflows.Manager.Inventory},
		Selected: func(ctx context.Context, canonicalPath string) ([]string, error) {
			return scanbase.SelectedScannerIDs(ctx, b.scanning.Registry, canonicalPath)
		},
		ScannedDigest: func(ctx context.Context, revision, rootPath, path string) string {
			snapshots := b.storage.SourceLedger.Snapshots
			entry, found, err := snapshots.Lookup(ctx, revision, rootPath, path)
			if err != nil || !found {
				return ""
			}
			digest, err := snapshots.Digest(ctx, entry)
			if err != nil {
				return ""
			}
			return digest
		},
	}
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(func(ctx context.Context, tctx tools.ToolContext, rootID, epoch string, readers *recordrelations.Readers) {
		if scope, ok := roots.scope(ctx, tctx, rootID, epoch); ok {
			scanProvider.BindRoot(readers, scope, tctx.Identity.SessionID)
		}
	})
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(func(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
		scanProvider.BindSession(readers, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
			return roots.sessionScope(ctx, tctx)
		})
	})
	if err := b.scanning.RegisterTools(b.execution.Host.Registry, b.execution.Rejections, b.settings.Service, b.workflows.Manager.Inventory, roots.toolScope); err != nil {
		return err
	}
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.execution.Host.Boundary, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}
