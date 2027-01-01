package app

import (
	"context"
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireScan() error {
	if _, err := b.security.LoadMatcher(b.startup.ctx, b.startup.cfg.TestSecretMatcher); err != nil {
		return err
	}
	b.sessions.Manager.Coordinator.Scans.Wait = coordinatorcontrol.ScanWaitState{
		InFlight: func(ctx context.Context, sessionID string) bool {
			if running, qErr := b.runningScans(ctx, sessionID); qErr != nil || len(running) > 0 {
				return true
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
	b.workerRuntime.ContextLoader.Scans = func(ctx context.Context, sess *api.Session) (scanbase.WorkerScanLister, error) {
		profile, err := b.sessions.Manager.Profiles.PromptToolProfile(ctx, sess)
		if err != nil || profile == "" {
			return nil, err
		}
		tctx, err := b.sessions.Manager.ToolContext.BuildSourceContext(ctx, sess, profile)
		if err != nil {
			return nil, err
		}
		reach, known := b.execution.Host.Boundary.ProfileRecordsReach(ctx, sess.ID, profile, recordaccess.Topology(tctx))
		if !known || !reach.CanRead(recordrelations.ScanFindings) {
			return nil, nil
		}
		scope, err := roots.toolScope(ctx, tctx)
		if err != nil || len(scope.Folders) == 0 {
			return nil, err
		}
		return access.WorkerScans{Scope: scope, Coordinator: b.scanning.Coordinator, Passes: b.scanning.Store.FullPasses}, nil
	}
	scanProvider := &scanrecords.Provider{
		Coordinator: b.scanning.Coordinator,
		Passes:      b.scanning.Store.FullPasses,
		Accounting:  workflowAccountingAdapter{inv: b.workflows.Manager.Inventory},
		Selected: func(ctx context.Context, canonicalPath string) ([]string, error) {
			return scanbase.SelectedScannerIDs(ctx, b.scanning.Registry, canonicalPath)
		},
		ScannedDigest: func(ctx context.Context, revision, rootPath, path string) (string, error) {
			snapshots := b.storage.SourceLedger.Snapshots
			entry, found, err := snapshots.Lookup(ctx, revision, rootPath, path)
			if errors.Is(err, sourcesnapshot.ErrSnapshotNotFound) {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			if !found {
				return "", nil
			}
			digest, err := snapshots.Digest(ctx, entry)
			if errors.Is(err, sourcesnapshot.ErrContentUnavailable) || errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			return digest, nil
		},
	}
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(func(ctx context.Context, tctx tools.ToolContext, rootID, epoch string, readers *recordrelations.Readers) {
		scope, ok, err := roots.scope(ctx, tctx, rootID, epoch)
		switch {
		case err != nil:
			scanProvider.BindUnreadRoot(readers, err)
		case ok:
			scanProvider.BindRoot(readers, scope, tctx.Identity.SessionID)
		}
	})
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(func(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
		scanProvider.BindSession(readers, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
			return roots.sessionScope(ctx, tctx)
		})
		b.scanning.Requests.BindReader(readers, tctx.Identity.SessionID)
	})
	b.scanning.ScopeOf = roots.toolScope
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}

// runningScans lists the unfinished scans a session asked for.
func (b *serveBuilder) runningScans(ctx context.Context, sessionID string) ([]string, error) {
	requested, err := b.scanning.Store.Reads.ListBySessionID(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var running []string
	for _, one := range requested {
		if one.Status.IsActive() {
			running = append(running, one.ID)
		}
	}
	return running, nil
}

// compareFinishedScan compares a scan with its baseline, or returns nil where
// the two cannot be compared.
func compareFinishedScan(ctx context.Context, scans scanbase.ScanCoordinator, scanID string) (*coordinatorcontrol.ScanComparison, error) {
	var refused *scanbase.CompareReject
	baseline, err := scanbase.ResolveCompareBaseline(ctx, scans, "", scanID, nil)
	if err != nil {
		if errors.As(err, &refused) {
			return nil, nil
		}
		return nil, err
	}
	compared, err := scans.Compare(ctx, baseline, scanID)
	if err != nil {
		if errors.As(err, &refused) {
			return nil, nil
		}
		return nil, err
	}
	return &coordinatorcontrol.ScanComparison{
		New: compared.NewCount, NewCritical: compared.NewByLevel[string(api.FindingLevelCritical)], Resolved: compared.ResolvedCount,
	}, nil
}
