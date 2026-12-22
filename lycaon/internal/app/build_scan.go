package app

import (
	"context"
	"strconv"

	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/pkg/api"
)

type workflowAccountingAdapter struct {
	inv *workflow.InventoryAccounting
}

func (a workflowAccountingAdapter) PreviewAccounting(ctx context.Context, sessionID, rootCanonicalPath string, selector scanfindings.SetAside, expectedRevision string) (scanrecords.AccountingPreview, error) {
	if a.inv == nil {
		return scanrecords.AccountingPreview{}, scanrecords.ErrScanAccountingNotInWorkflow
	}
	res, err := a.inv.PreviewAccounting(ctx, sessionID, rootCanonicalPath, selector, expectedRevision)
	if err != nil {
		return scanrecords.AccountingPreview{}, err
	}
	rows := make([]scanrecords.AccountingRow, 0, len(res.Groups))
	for _, g := range res.Groups {
		rows = append(rows, scanrecords.AccountingRow{
			GroupID:        g.ID,
			Status:         g.Status,
			Selected:       g.Selected,
			Candidate:      g.Candidate,
			Locationless:   g.Locationless,
			MixedLocations: g.MixedLocations,
		})
	}
	return scanrecords.AccountingPreview{
		PassID:            res.PassID,
		InventoryRevision: res.InventoryRevision,
		WorkflowRevision:  strconv.FormatInt(res.WorkflowRevision, 10),
		ScopeComplete:     res.ScopeComplete,
		IsSubtotal:        res.IsSubtotal,
		Rows:              rows,
	}, nil
}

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
				if requestedScan.Status == api.CodeScanStatusPending || requestedScan.Status == api.CodeScanStatusRunning {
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
		b.scanning.Cadence.RootResolver = func(ctx context.Context, canonicalPath string) ([]scanbase.RequiredRoot, error) {
			projects, err := b.storage.Projects.List(ctx)
			if err != nil {
				return nil, err
			}
			for _, p := range projects {
				matched := false
				roots := make([]scanbase.RequiredRoot, 0, len(p.Roots))
				for _, r := range p.Roots {
					cp, cErr := scanbase.CanonicalPath(r.Path)
					if cErr != nil {
						cp = r.Path
					}
					if cp == canonicalPath {
						matched = true
					}
					if r.ID != "" {
						roots = append(roots, scanbase.RequiredRoot{
							RootID:      r.ID,
							Incarnation: strconv.Itoa(p.RootsGeneration),
						})
					}
				}
				if matched {
					return roots, nil
				}
			}
			return nil, nil
		}
		b.scanning.Cadence.RootIdentity = func(ctx context.Context, canonicalPath string) (scanbase.RequiredRoot, bool) {
			projects, err := b.storage.Projects.List(ctx)
			if err != nil {
				return scanbase.RequiredRoot{}, false
			}
			for _, p := range projects {
				for _, r := range p.Roots {
					cp, cErr := scanbase.CanonicalPath(r.Path)
					if cErr != nil {
						cp = r.Path
					}
					if cp == canonicalPath && r.ID != "" {
						return scanbase.RequiredRoot{
							RootID:      r.ID,
							Incarnation: strconv.Itoa(p.RootsGeneration),
						}, true
					}
				}
			}
			return scanbase.RequiredRoot{}, false
		}
		b.scanning.Cadence.ProofAudience = func(_ context.Context, sessionID, _ string) string {
			return scanbase.BoundAudience(sessionID, "workflow")
		}
		if b.scanning.Obligation != nil {
			b.scanning.Obligation.RootForPath = func(ctx context.Context, canonicalPath string) (string, bool) {
				root, ok := b.scanning.Cadence.RootIdentity(ctx, canonicalPath)
				return root.RootID, ok
			}
		}
	}
	scanProvider := &scanrecords.Provider{
		Coordinator: b.scanning.Coordinator,
		Passes:      b.scanning.Store.FullPasses,
		Accounting:  workflowAccountingAdapter{inv: b.workflows.Manager.Inventory},
	}
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(func(_ context.Context, _ *api.Session, tctx tools.ToolContext, rootID string, readers *recordrelations.Readers) {
		var scope scanrecords.RootScope
		for _, r := range tctx.Source.Roots {
			if r.ID != rootID || r.Outside {
				continue
			}
			canonical, err := scanbase.CanonicalPath(r.Path)
			if err != nil {
				canonical = r.Path
			}
			scope = scanrecords.RootScope{
				RootID:        r.ID,
				CanonicalPath: canonical,
				Audience:      scanbase.BoundAudience(tctx.Identity.SessionID, tctx.ProfileID()),
			}
			break
		}
		if scope.RootID == "" {
			return
		}
		scanProvider.BindRoot(readers, scope, tctx.Identity.SessionID)
	})
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(func(_ context.Context, _ *api.Session, tctx tools.ToolContext, readers *recordrelations.Readers) {
		var roots []scanrecords.RootScope
		for _, r := range tctx.Source.Roots {
			if r.Outside || r.ID == "" {
				continue
			}
			canonical, err := scanbase.CanonicalPath(r.Path)
			if err != nil {
				canonical = r.Path
			}
			roots = append(roots, scanrecords.RootScope{
				RootID:        r.ID,
				CanonicalPath: canonical,
				Audience:      scanbase.BoundAudience(tctx.Identity.SessionID, tctx.ProfileID()),
			})
		}
		scanProvider.BindSession(readers, roots)
	})
	if err := b.scanning.RegisterTools(b.execution.Host.Registry, b.execution.Rejections, b.settings.Service, b.workflows.Manager.Inventory); err != nil {
		return err
	}
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.execution.Host.Boundary, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}
