package survey

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type summaryTreeOpener interface {
	OpenSummary(ctx context.Context, projectID string, root sourcecatalog.Root, scope sourcecatalog.TreeScope, wait time.Duration) (*sourcecatalog.SummaryReader, sourcecatalog.TreeStatus, error)
	OpenDependencySummary(ctx context.Context, projectID string, root sourcecatalog.Root, scope sourcecatalog.TreeScope) (*sourcecatalog.SummaryReader, sourcecatalog.TreeStatus, error)
}

// Access is bound once from host facts; gathering services cannot replace its authority.
type summaryAccess struct {
	reads         *projectpaths.ReadSession
	boundary      *sandbox.Boundary
	catalog       sourceInventoryCatalog
	trees         summaryTreeOpener
	literalsIndex *sourcecatalog.LiteralSearch
	projectID     string
	profileID     string
	activeRoot    string
	roots         []projectroot.RootRef
	activeRootID  string
	drafts        func(context.Context) sourceview.DraftOverlay
	literals      func(context.Context, string, []string, sandbox.SurveyOptions, func(grepMatch)) error
}

func newSummaryAccess(boundary *sandbox.Boundary, reads *projectpaths.ReadSession, tctx tools.ToolContext, catalog *sourcecatalog.Catalog) *summaryAccess {
	// The call's root set remains stable while observers update their own projections.
	tctx.Source.Roots = append([]projectroot.RootRef(nil), tctx.Source.Roots...)
	access := &summaryAccess{
		reads: reads, boundary: boundary, catalog: catalogOrProcess(catalog), trees: catalogOrProcess(catalog).Trees, literalsIndex: catalogOrProcess(catalog).Literals,
		projectID: tctx.Identity.ProjectID, profileID: tctx.ProfileID(), activeRoot: tctx.ActiveRootPath(),
		roots: tctx.Source.Roots, activeRootID: tctx.Source.ActiveRootID,
		drafts: func(ctx context.Context) sourceview.DraftOverlay { return sourceview.DraftsFor(ctx, tctx) },
	}
	access.literals = func(ctx context.Context, path string, terms []string, policy sandbox.SurveyOptions, visit func(grepMatch)) error {
		return scanLiteralMatches(ctx, boundary, catalog, tctx, path, terms, policy, visit)
	}
	return access
}

func (a *summaryAccess) qualify(root projectroot.RootRef, abs string) string {
	if len(a.roots) == 0 {
		return abs
	}
	return projectroot.Qualify(a.roots, a.activeRootID, root, abs)
}
