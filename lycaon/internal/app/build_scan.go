package app

import (
	"context"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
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
		b.scanning.Cadence.RootResolver = func(ctx context.Context, projectID, canonicalPath string) ([]scanbase.RequiredRoot, error) {
			projects, err := b.storage.Projects.List(ctx)
			if err != nil {
				return nil, err
			}
			if projectID != "" {
				for _, p := range projects {
					if p.ID != projectID {
						continue
					}
					roots := make([]scanbase.RequiredRoot, 0, len(p.Roots))
					for _, r := range p.Roots {
						if r.ID != "" && r.Kind != project.RootKindOutside {
							cp, cErr := scanbase.CanonicalPath(r.Path)
							if cErr != nil {
								cp = r.Path
							}
							roots = append(roots, scanbase.RequiredRoot{
								RootID:        r.ID,
								Incarnation:   strconv.Itoa(p.RootsGeneration),
								ProjectID:     p.ID,
								CanonicalPath: cp,
							})
						}
					}
					return roots, nil
				}
				return nil, nil
			}
			// Without an explicit requesting project, resolve only the single
			// matching root when ownership is unambiguous; never guess the first
			// project when multiple projects share canonicalPath.
			var matched []scanbase.RequiredRoot
			for _, p := range projects {
				for _, r := range p.Roots {
					if r.Kind == project.RootKindOutside {
						continue
					}
					cp, cErr := scanbase.CanonicalPath(r.Path)
					if cErr != nil {
						cp = r.Path
					}
					if cp == canonicalPath && r.ID != "" {
						matched = append(matched, scanbase.RequiredRoot{
							RootID:        r.ID,
							Incarnation:   strconv.Itoa(p.RootsGeneration),
							ProjectID:     p.ID,
							CanonicalPath: cp,
						})
					}
				}
			}
			if len(matched) == 1 {
				return matched, nil
			}
			return nil, nil
		}
		b.scanning.Cadence.RootIdentity = func(ctx context.Context, projectID, canonicalPath string) (scanbase.RequiredRoot, bool) {
			projects, err := b.storage.Projects.List(ctx)
			if err != nil {
				return scanbase.RequiredRoot{}, false
			}
			var matched []scanbase.RequiredRoot
			for _, p := range projects {
				if projectID != "" && p.ID != projectID {
					continue
				}
				for _, r := range p.Roots {
					if r.Kind == project.RootKindOutside {
						continue
					}
					cp, cErr := scanbase.CanonicalPath(r.Path)
					if cErr != nil {
						cp = r.Path
					}
					if cp == canonicalPath && r.ID != "" {
						matched = append(matched, scanbase.RequiredRoot{
							RootID:        r.ID,
							Incarnation:   strconv.Itoa(p.RootsGeneration),
							ProjectID:     p.ID,
							CanonicalPath: cp,
						})
					}
				}
			}
			if len(matched) == 1 {
				return matched[0], true
			}
			return scanbase.RequiredRoot{}, false
		}
		b.scanning.Cadence.RootIdentities = func(ctx context.Context, canonicalPath string) []scanbase.RequiredRoot {
			projects, err := b.storage.Projects.List(ctx)
			if err != nil {
				return nil
			}
			var out []scanbase.RequiredRoot
			for _, p := range projects {
				for _, r := range p.Roots {
					if r.Kind == project.RootKindOutside {
						continue
					}
					cp, cErr := scanbase.CanonicalPath(r.Path)
					if cErr != nil {
						cp = r.Path
					}
					if cp == canonicalPath && r.ID != "" {
						out = append(out, scanbase.RequiredRoot{
							RootID:        r.ID,
							Incarnation:   strconv.Itoa(p.RootsGeneration),
							ProjectID:     p.ID,
							CanonicalPath: cp,
						})
					}
				}
			}
			return out
		}
		b.scanning.Cadence.ProofAudience = func(_ context.Context, sessionID, _ string) string {
			return scanbase.BoundAudience(sessionID, "workflow")
		}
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
					profile := strings.TrimSpace(sess.AgentType)
					if profile == "" {
						profile = "coordinator"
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
				root, ok := b.scanning.Cadence.RootIdentity(ctx, "", canonicalPath)
				return root.RootID, ok
			}
			b.scanning.Obligation.RootsForPath = func(ctx context.Context, canonicalPath string) []string {
				roots := b.scanning.Cadence.RootIdentities(ctx, canonicalPath)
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
	}
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(func(ctx context.Context, _ *api.Session, tctx tools.ToolContext, rootID, incarnation string, readers *recordrelations.Readers) {
		projectID := strings.TrimSpace(tctx.Identity.ProjectID)
		if projectID == "" || strings.TrimSpace(rootID) == "" {
			return
		}
		// Validate the logical (projectID, rootID, incarnation) against live
		// project state so detached or stale-generation roots fail closed.
		liveInc := ""
		if b.storage.Projects != nil {
			p, err := b.storage.Projects.Get(ctx, projectID)
			if err != nil || p == nil {
				return
			}
			liveInc = strconv.Itoa(p.RootsGeneration)
			if incarnation != "" && incarnation != liveInc {
				return
			}
			attached := false
			for _, pr := range p.Roots {
				if pr.ID == rootID && pr.Kind != project.RootKindOutside {
					attached = true
					break
				}
			}
			if !attached {
				return
			}
		} else {
			liveInc = incarnation
		}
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
				ProjectID:       projectID,
				RootID:          r.ID,
				RootIncarnation: liveInc,
				CanonicalPath:   canonical,
				Audience:        scanbase.BoundAudience(tctx.Identity.SessionID, tctx.ProfileID()),
			}
			break
		}
		if scope.RootID == "" {
			return
		}
		scanProvider.BindRoot(readers, scope, tctx.Identity.SessionID)
	})
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(func(ctx context.Context, _ *api.Session, tctx tools.ToolContext, readers *recordrelations.Readers) {
		projectID := strings.TrimSpace(tctx.Identity.ProjectID)
		if projectID == "" {
			return
		}
		liveInc := ""
		attachedRoots := map[string]bool{}
		if b.storage.Projects != nil {
			p, err := b.storage.Projects.Get(ctx, projectID)
			if err != nil || p == nil {
				return
			}
			liveInc = strconv.Itoa(p.RootsGeneration)
			if tctx.Host.Databases != nil && strconv.FormatInt(tctx.Host.Databases.Epoch(), 10) != liveInc {
				return
			}
			for _, pr := range p.Roots {
				if pr.ID != "" && pr.Kind != project.RootKindOutside {
					attachedRoots[pr.ID] = true
				}
			}
		} else if tctx.Host.Databases != nil {
			liveInc = strconv.FormatInt(tctx.Host.Databases.Epoch(), 10)
		}
		var roots []scanrecords.RootScope
		for _, r := range tctx.Source.Roots {
			if r.Outside || r.ID == "" {
				continue
			}
			if len(attachedRoots) > 0 && !attachedRoots[r.ID] {
				continue
			}
			canonical, err := scanbase.CanonicalPath(r.Path)
			if err != nil {
				canonical = r.Path
			}
			roots = append(roots, scanrecords.RootScope{
				ProjectID:       projectID,
				RootID:          r.ID,
				RootIncarnation: liveInc,
				CanonicalPath:   canonical,
				Audience:        scanbase.BoundAudience(tctx.Identity.SessionID, tctx.ProfileID()),
			})
		}
		scanProvider.BindSession(readers, projectID, roots)
	})
	if err := b.scanning.RegisterTools(b.execution.Host.Registry, b.execution.Rejections, b.settings.Service, b.workflows.Manager.Inventory); err != nil {
		return err
	}
	return b.workflows.RegisterTools(b.execution.Host.Registry, b.execution.Host.Boundary, b.storage.Sessions.Sessions, b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects))
}
