package app

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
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

// scanRootIdentity resolves the one project root at canonicalPath. Without a
// project it fails when several projects share the path.
func (b *serveBuilder) scanRootIdentity(ctx context.Context, projectID, canonicalPath string) (scanbase.RequiredRoot, bool) {
	matched := slices.DeleteFunc(b.scanRootIdentities(ctx, canonicalPath), func(r scanbase.RequiredRoot) bool {
		return projectID != "" && r.ProjectID != projectID
	})
	if len(matched) != 1 {
		return scanbase.RequiredRoot{}, false
	}
	return matched[0], true
}

func (b *serveBuilder) scanRootIdentities(ctx context.Context, canonicalPath string) []scanbase.RequiredRoot {
	projects, err := b.storage.Projects.List(ctx)
	if err != nil {
		return nil
	}
	var out []scanbase.RequiredRoot
	for _, p := range projects {
		for _, r := range p.Roots {
			if r.ID == "" || r.Kind == project.RootKindOutside || scanRootPath(r.Path) != canonicalPath {
				continue
			}
			out = append(out, scanbase.RequiredRoot{
				RootID:        r.ID,
				Incarnation:   r.Incarnation(),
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

// scanRootScope is what one invocation may read of a root's scans. epoch is the
// project root set the invocation's databases were opened with; after a later
// attach or detach it no longer names live roots, and the read gets nothing.
func (b *serveBuilder) scanRootScope(ctx context.Context, tctx tools.ToolContext, rootID, epoch string) (scanrecords.RootScope, bool) {
	projectID := strings.TrimSpace(tctx.Identity.ProjectID)
	if projectID == "" || strings.TrimSpace(rootID) == "" || b.storage.Projects == nil {
		return scanrecords.RootScope{}, false
	}
	p, err := b.storage.Projects.Get(ctx, projectID)
	if err != nil || p == nil || epoch != "" && epoch != strconv.Itoa(p.RootsGeneration) {
		return scanrecords.RootScope{}, false
	}
	attached := slices.IndexFunc(p.Roots, func(r project.Root) bool { return r.ID == rootID && r.Kind != project.RootKindOutside })
	bound := slices.IndexFunc(tctx.Source.Roots, func(r projectroot.RootRef) bool { return r.ID == rootID && !r.Outside })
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
		Readable:        b.rootReadable(tctx, root),
	}, true
}
