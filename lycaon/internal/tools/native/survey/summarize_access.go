package survey

import (
	"context"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/summarize"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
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

// Only a complete, exact source window can establish the same document basis
// as read. Internal gathering and partial summaries cannot advance it.
func rememberSummaryReads(ctx context.Context, tctx tools.ToolContext, windows []summarize.PackWindow) {
	for _, window := range windows {
		if window.Inline || window.StartLine != 1 || window.Body == "" {
			continue
		}
		resolved, ok := resolveSummaryWindow(tctx, window)
		if !ok {
			continue
		}
		documents, address, ok := sourceview.DocumentsFor(tctx, resolved)
		if !ok {
			continue
		}
		branch, err := tctx.SourceBranch(address.RootID)
		if err != nil {
			continue
		}
		doc, open, err := documents.OpenDocument(ctx, tctx.Identity.ProjectID, branch, address.RootID, address.Path)
		if err != nil || !open {
			continue
		}
		lines := toolkit.SplitLines(doc.Text)
		if window.EndLine != len(lines) || window.Body != hostmarker.FormatNumberedLines(lines, 1) {
			continue
		}
		documents.RememberAgentRead(tctx.Identity.ProjectID, tctx.Identity.SessionID, doc)
	}
}

// resolveSummaryWindow locates a file window by the root identity it carries.
func resolveSummaryWindow(tctx tools.ToolContext, window summarize.PackWindow) (projectpaths.Resolved, bool) {
	if window.RootID == "" || window.ScopeRel == "" || window.ScopeRel == "." {
		return projectpaths.Resolved{}, false
	}
	for _, root := range tctx.Source.Roots {
		if root.ID == window.RootID {
			return projectpaths.Resolved{Root: root, ScopeRel: window.ScopeRel, Abs: filepath.Join(root.Path, filepath.FromSlash(window.ScopeRel)), DisplayPath: window.Path}, true
		}
	}
	return projectpaths.Resolved{}, false
}
