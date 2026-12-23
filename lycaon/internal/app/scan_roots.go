package app

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow"
)

type workflowAccountingAdapter struct {
	inv *workflow.InventoryAccounting
}

func (a workflowAccountingAdapter) RunInventory(ctx context.Context, sessionID string, scope scanfindings.InventoryScope) (scanrecords.RunInventory, error) {
	inventory, settled, err := a.inv.RunInventory(ctx, sessionID, scope)
	if err != nil || !settled {
		return scanrecords.RunInventory{}, err
	}
	out := scanrecords.RunInventory{Revision: inventory.Revision}
	for _, scan := range inventory.Scans {
		out.ScanIDs = append(out.ScanIDs, scan.ID)
	}
	return out, nil
}

func (a workflowAccountingAdapter) PreviewAccounting(ctx context.Context, sessionID string, scope scanfindings.InventoryScope, selector scanfindings.SetAside, expectedRevision string) (scanrecords.AccountingPreview, error) {
	res, err := a.inv.PreviewAccounting(ctx, sessionID, scope, selector, expectedRevision)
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
		InventoryRevision: res.Revision,
		WorkflowRevision:  strconv.FormatInt(res.WorkflowRevision, 10),
		ScopeComplete:     res.ScopeComplete,
		Withheld:          res.Withheld,
		IsSubtotal:        res.IsSubtotal,
		Rows:              rows,
	}, nil
}

// scanRoots answers which project folder a scanned path is, and what a session
// or one of its calls may see of that folder's scans.
type scanRoots struct {
	projects *project.SQLRegistry
	sessions store.SessionRepository
	manager  *session.Host
	host     *toolhost.Runtime
}

// identity resolves the one project root at canonicalPath. Without a
// project it fails when several projects share the path.
func (r scanRoots) identity(ctx context.Context, projectID, canonicalPath string) (scanbase.RequiredRoot, bool) {
	matched := slices.DeleteFunc(r.identities(ctx, canonicalPath), func(root scanbase.RequiredRoot) bool {
		return projectID != "" && root.ProjectID != projectID
	})
	if len(matched) != 1 {
		return scanbase.RequiredRoot{}, false
	}
	return matched[0], true
}

func (r scanRoots) identities(ctx context.Context, canonicalPath string) []scanbase.RequiredRoot {
	projects, err := r.projects.List(ctx)
	if err != nil {
		return nil
	}
	var out []scanbase.RequiredRoot
	for _, p := range projects {
		for _, root := range p.Roots {
			if root.ID == "" || root.Kind == project.RootKindOutside || scanRootPath(root.Path) != canonicalPath {
				continue
			}
			out = append(out, scanbase.RequiredRoot{
				RootID:        root.ID,
				Incarnation:   root.Incarnation(),
				ProjectID:     p.ID,
				CanonicalPath: canonicalPath,
			})
		}
	}
	return out
}

func scanRootPath(path string) string {
	if canonical, err := scanbase.CanonicalPath(path); err == nil {
		return canonical
	}
	return path
}

// scope is what one invocation may read of a root's scans. epoch is the
// project root set the invocation's databases were opened with; after a later
// attach or detach it no longer names live roots, and the read gets nothing.
func (r scanRoots) scope(ctx context.Context, tctx tools.ToolContext, rootID, epoch string) (scanrecords.RootScope, bool) {
	projectID := strings.TrimSpace(tctx.Identity.ProjectID)
	if projectID == "" || strings.TrimSpace(rootID) == "" || r.projects == nil {
		return scanrecords.RootScope{}, false
	}
	p, err := r.projects.Get(ctx, projectID)
	if err != nil || p == nil || epoch != "" && epoch != strconv.Itoa(p.RootsGeneration) {
		return scanrecords.RootScope{}, false
	}
	attached := slices.IndexFunc(p.Roots, func(root project.Root) bool { return root.ID == rootID && root.Kind != project.RootKindOutside })
	bound := slices.IndexFunc(tctx.Source.Roots, func(ref projectroot.RootRef) bool { return ref.ID == rootID && !ref.Outside })
	if attached < 0 || bound < 0 {
		return scanrecords.RootScope{}, false
	}
	root := tctx.Source.Roots[bound]
	return scanrecords.RootScope{
		ProjectID:       projectID,
		RootID:          rootID,
		RootIncarnation: p.Roots[attached].Incarnation(),
		CanonicalPath:   scanRootPath(root.Path),
		Audience:        scanbase.SessionProofAudience(tctx.Identity.SessionID),
		Readable:        rootReadable(r.host, tctx, root),
	}, true
}

// visible reports whether a session may read the folder rootID at all.
func (r scanRoots) visible(ctx context.Context, sessionID, rootID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	rootID = strings.TrimSpace(rootID)
	if sessionID == "" || rootID == "" || r.sessions == nil || r.manager == nil || r.manager.Workspace == nil {
		return false
	}
	sess, err := r.sessions.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return false
	}
	// Worker/child sessions pinned to a specific workspace root cannot
	// claim visibility of sibling roots outside their assignment.
	if sess.ParentSessionID != "" && strings.TrimSpace(sess.WorkspaceRootID) != "" && strings.TrimSpace(sess.WorkspaceRootID) != rootID {
		return false
	}
	refs, err := r.manager.Workspace.Roots(ctx, sess)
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
		if r.host != nil && r.host.Boundary != nil {
			profile := "coordinator"
			if r.manager.Profiles != nil {
				if profs := r.manager.Profiles.ForSession(ctx, sess); len(profs) > 0 && strings.TrimSpace(profs[0].ID) != "" {
					profile = strings.TrimSpace(profs[0].ID)
				}
			}
			if _, cErr := r.host.Boundary.CompileReadScope(ctx, ref.Path, profile); cErr != nil {
				return false
			}
		}
		return true
	}
	return false
}

// projectPaths lists the folders a project scans.
func (r scanRoots) projectPaths(ctx context.Context, projectID string) ([]string, error) {
	p, err := r.projects.Get(ctx, projectID)
	if err != nil || p == nil {
		return nil, err
	}
	out := make([]string, 0, len(p.Roots))
	for _, root := range p.Roots {
		if root.Kind != project.RootKindOutside && strings.TrimSpace(root.Path) != "" {
			out = append(out, root.Path)
		}
	}
	return out, nil
}

func (r scanRoots) ids(ctx context.Context, canonicalPath string) []string {
	matched := r.identities(ctx, canonicalPath)
	out := make([]string, 0, len(matched))
	for _, root := range matched {
		out = append(out, root.RootID)
	}
	return out
}

// sessionScope admits a session's own summary only while the session is still
// in the project its call names.
func (r scanRoots) sessionScope(ctx context.Context, identity tools.InvocationIdentity) scanrecords.SessionSummaryScope {
	scope := scanrecords.SessionSummaryScope{
		ProjectID: strings.TrimSpace(identity.ProjectID), SessionID: strings.TrimSpace(identity.SessionID),
	}
	scope.Authorized = scope.ProjectID != "" && scope.SessionID != ""
	if scope.Authorized && r.sessions != nil {
		sess, err := r.sessions.Get(ctx, scope.SessionID)
		scope.Authorized = err == nil && sess != nil && sess.ProjectID == scope.ProjectID
	}
	if scope.Authorized && r.projects != nil {
		p, err := r.projects.Get(ctx, scope.ProjectID)
		scope.Authorized = err == nil && p != nil
	}
	return scope
}
