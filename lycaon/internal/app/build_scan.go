package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow"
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
	if b.scanning.Cadence != nil && b.storage.Projects != nil {
		b.scanning.Cadence.RootIdentity = b.scanRootIdentity
		b.scanning.Cadence.RootIdentities = b.scanRootIdentities
		b.scanning.Cadence.RootVisible = func(ctx context.Context, sessionID, rootID string) bool {
			sessionID = strings.TrimSpace(sessionID)
			rootID = strings.TrimSpace(rootID)
			if sessionID == "" || rootID == "" || b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Workspace == nil {
				return false
			}
			sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
			if err != nil || sess == nil {
				return false
			}
			// Worker/child sessions pinned to a specific workspace root cannot
			// claim visibility of sibling roots outside their assignment.
			if sess.ParentSessionID != "" && strings.TrimSpace(sess.WorkspaceRootID) != "" && strings.TrimSpace(sess.WorkspaceRootID) != rootID {
				return false
			}
			refs, err := b.sessions.Manager.Workspace.Roots(ctx, sess)
			if err != nil {
				return false
			}
			for _, ref := range refs {
				if ref.ID != rootID || ref.Outside || strings.TrimSpace(ref.Path) == "" {
					continue
				}
				if confine.PathObservationRestricted(ref.Path) {
					return false
				}
				if b.execution.Host != nil && b.execution.Host.Boundary != nil {
					profile := "coordinator"
					if b.sessions.Manager.Profiles != nil {
						if profs := b.sessions.Manager.Profiles.ForSession(ctx, sess); len(profs) > 0 && strings.TrimSpace(profs[0].ID) != "" {
							profile = strings.TrimSpace(profs[0].ID)
						}
					}
					if _, cErr := b.execution.Host.Boundary.CompileReadScope(ctx, ref.Path, profile); cErr != nil {
						return false
					}
				}
				return true
			}
			return false
		}
		if b.scanning.Obligation != nil {
			b.scanning.Obligation.ProjectRoots = func(ctx context.Context, projectID string) ([]string, error) {
				p, err := b.storage.Projects.Get(ctx, projectID)
				if err != nil || p == nil {
					return nil, err
				}
				out := make([]string, 0, len(p.Roots))
				for _, r := range p.Roots {
					if r.Kind != project.RootKindOutside && strings.TrimSpace(r.Path) != "" {
						out = append(out, r.Path)
					}
				}
				return out, nil
			}
			b.scanning.Obligation.RootForPath = func(ctx context.Context, canonicalPath string) (string, bool) {
				root, ok := b.scanRootIdentity(ctx, "", canonicalPath)
				return root.RootID, ok
			}
			b.scanning.Obligation.RootsForPath = func(ctx context.Context, canonicalPath string) []string {
				roots := b.scanRootIdentities(ctx, canonicalPath)
				out := make([]string, 0, len(roots))
				for _, r := range roots {
					out = append(out, r.RootID)
				}
				return out
			}
			b.scanning.Obligation.ReconcileProofs = b.scanning.Cadence.ReconcilePassRootProofs
		}
	}
	scanProvider := &scanrecords.Provider{
		Coordinator: b.scanning.Coordinator,
		Passes:      b.scanning.Store.FullPasses,
		Accounting:  workflowAccountingAdapter{inv: b.workflows.Manager.Inventory},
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
		if scope, ok := b.scanRootScope(ctx, tctx, rootID, epoch); ok {
			scanProvider.BindRoot(readers, scope, tctx.Identity.SessionID)
		}
	})
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(func(ctx context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
		projectID := strings.TrimSpace(tctx.Identity.ProjectID)
		sessionID := strings.TrimSpace(tctx.Identity.SessionID)
		authorized := projectID != "" && sessionID != ""
		if authorized && b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil {
			sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
			if err != nil || sess == nil || sess.ProjectID != projectID {
				authorized = false
			}
		}
		if authorized && b.storage.Projects != nil {
			p, err := b.storage.Projects.Get(ctx, projectID)
			if err != nil || p == nil {
				authorized = false
			}
		}
		scanProvider.BindSession(readers, scanrecords.SessionSummaryScope{
			ProjectID:  projectID,
			SessionID:  sessionID,
			Authorized: authorized,
		})
	})
	if err := b.scanning.RegisterTools(b.execution.Host.Registry, b.execution.Rejections, b.settings.Service, b.workflows.Manager.Inventory); err != nil {
		return err
	}
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.execution.Host.Boundary, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}
