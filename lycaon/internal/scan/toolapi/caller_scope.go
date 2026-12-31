package toolapi

import (
	"context"
	"path/filepath"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// AuthorizedFolder binds one visible project folder to its compiled path
// policy for scan tool reads.
type AuthorizedFolder struct {
	RootID        string
	Incarnation   string
	CanonicalPath string
	Inventory     scanfindings.InventoryScope
}

// CallerScope is the invocation's authorized folders and compiled path
// policies for scan tool reads, resolved from the same root and path
// authority as SQL record relations.
type CallerScope struct {
	Enforced  bool
	ProjectID string
	Folders   []AuthorizedFolder
	workerID  string
	parentID  string
	sessionID string
}

func (v ResultViews) resolveCallerScope(ctx context.Context, tctx tools.ToolContext) (CallerScope, error) {
	if v.ResolveScope == nil {
		return CallerScope{}, nil
	}
	scope, err := v.ResolveScope(ctx, tctx)
	if err != nil {
		return CallerScope{}, err
	}
	scope.Enforced = true
	scope.workerID = tctx.Identity.WorkerRecordID
	scope.parentID = tctx.Identity.ParentSessionID
	scope.sessionID = tctx.Identity.SessionID
	return scope, nil
}

func normalizeScopePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// FolderForPath returns the authorized folder matching canonicalPath.
func (s CallerScope) FolderForPath(canonicalPath string) (AuthorizedFolder, bool) {
	target := normalizeScopePath(canonicalPath)
	if target == "" {
		return AuthorizedFolder{}, false
	}
	for _, f := range s.Folders {
		if normalizeScopePath(f.CanonicalPath) == target {
			return f, true
		}
	}
	return AuthorizedFolder{}, false
}

// AuthorizeScan reports whether rec is readable by this invocation and returns
// its matched AuthorizedFolder. An explicit foreign scan ID cannot confer access.
func (s CallerScope) AuthorizeScan(ctx context.Context, passes *scanbase.FullPassStore, rec *api.CodeScan) (AuthorizedFolder, bool, error) {
	if rec != nil && passes != nil {
		worker, err := passes.WorkerSource(ctx, rec.ID)
		if err != nil {
			return AuthorizedFolder{}, false, err
		}
		if worker != nil {
			folder, ok := s.workerFolder(worker)
			return folder, ok, nil
		}
	}
	if !s.Enforced {
		return AuthorizedFolder{}, rec != nil, nil
	}
	if rec == nil {
		return AuthorizedFolder{}, false, nil
	}
	folder, ok := s.FolderForPath(rec.CanonicalPath)
	if !ok {
		return AuthorizedFolder{}, false, nil
	}
	if passes != nil && s.ProjectID != "" && folder.RootID != "" {
		passID, allowed, err := passes.ResolveScanPassForScope(ctx, s.ProjectID, folder.RootID, folder.Incarnation, folder.CanonicalPath, rec.ID)
		if err != nil {
			return AuthorizedFolder{}, false, err
		}
		if !allowed {
			return AuthorizedFolder{}, false, nil
		}
		if passID != "" {
			pass, err := passes.FullPass(ctx, passID)
			if err != nil || pass == nil {
				return AuthorizedFolder{}, false, err
			}
			_, _, accepted := s.ScopeFullPass(*pass)
			folder, ok = accepted[normalizeScopePath(rec.CanonicalPath)]
			return folder, ok, nil
		}
	}
	return folder, true, nil
}

// NarrowScan applies folder's compiled path policy to rec via InventoryScope.ViewScan,
// narrowing findings, counts, paths, warnings, guidance, and ignored entries.
// Unrestricted profiles keep stored totals when details are pruned.
func (s CallerScope) NarrowScan(rec api.CodeScan, folder AuthorizedFolder) (api.CodeScan, scanfindings.ScanCounts, bool) {
	if !s.Enforced {
		return rec, scanfindings.ScanCounts{}, false
	}
	scoped, counts := folder.Inventory.ViewScan(rec)
	withheld := counts.Withheld

	if len(scoped.TargetPaths) > 0 {
		kept := folder.Inventory.PathsReadable(scoped.TargetPaths)
		if len(kept) < len(scoped.TargetPaths) {
			withheld = true
		}
		scoped.TargetPaths = kept
	}
	if len(scoped.DeletedPaths) > 0 {
		kept := folder.Inventory.PathsReadable(scoped.DeletedPaths)
		if len(kept) < len(scoped.DeletedPaths) {
			withheld = true
		}
		scoped.DeletedPaths = kept
	}

	rawWarnings := scoped.Warnings
	if rawWarnings == nil {
		rawWarnings = scanbase.WarningsFromResult(scoped.Result)
	}
	if len(rawWarnings) > 0 {
		kept := make([]api.ScanWarning, 0, len(rawWarnings))
		for _, w := range rawWarnings {
			if folder.Inventory.PathReadable(w.File) {
				kept = append(kept, w)
			} else {
				withheld = true
			}
		}
		scoped.Warnings = kept
		scoped.WarningSummary = scanbase.SummarizeWarnings(kept)
	}

	if len(scoped.Ignored) > 0 {
		kept := make([]api.ScanIgnoredFinding, 0, len(scoped.Ignored))
		for _, ig := range scoped.Ignored {
			if folder.Inventory.PathReadable(ig.File) {
				kept = append(kept, ig)
			} else {
				withheld = true
			}
		}
		scoped.Ignored = kept
	}
	if len(scoped.TopLocations) > 0 {
		kept := make([]api.BoardScanTopLocation, 0, len(scoped.TopLocations))
		for _, loc := range scoped.TopLocations {
			if folder.Inventory.PathReadable(loc.URI) {
				kept = append(kept, loc)
			} else {
				withheld = true
			}
		}
		scoped.TopLocations = kept
	}

	if len(scoped.Guidance) > 0 {
		kept, dropped := narrowGuidance(scoped.Guidance, scoped.Findings, folder.Inventory, len(rec.Findings) > 0)
		scoped.Guidance = kept
		withheld = withheld || dropped
	}

	if scoped.Delta != nil {
		deltaCopy := *scoped.Delta
		if len(deltaCopy.UnavailablePaths) > 0 {
			kept := folder.Inventory.PathsReadable(deltaCopy.UnavailablePaths)
			if len(kept) < len(deltaCopy.UnavailablePaths) {
				withheld = true
			}
			deltaCopy.UnavailablePaths = kept
		}
		scoped.Delta = &deltaCopy
	}

	if !counts.Known {
		scoped.Findings = nil
		scoped.FindingsCount = 0
		scoped.FindingsStored = nil
		scoped.FindingsByLevel = nil
		scoped.FindingsByKind = nil
		scoped.UnmappedCount = 0
		scoped.Guidance = nil
		scoped.CoverageStatus = ""
	} else if withheld || folder.Inventory.Limited() {
		if len(scoped.Findings) > 0 {
			scoped.FindingsByKind = scanbase.CountFindingsByKind(scoped.Findings)
			scoped.UnmappedCount = scanbase.CountUnmappedSAST(scoped.Findings)
		} else {
			scoped.FindingsByKind = nil
			scoped.UnmappedCount = 0
		}
	} else if len(scoped.Findings) > 0 {
		if len(scoped.FindingsByKind) == 0 {
			scoped.FindingsByKind = scanbase.CountFindingsByKind(scoped.Findings)
		}
		if scoped.UnmappedCount == 0 {
			scoped.UnmappedCount = scanbase.CountUnmappedSAST(scoped.Findings)
		}
	}
	if withheld || folder.Inventory.Limited() || !counts.Known {
		scoped.FindingsMerged = 0
		if scoped.Delta != nil {
			scoped.Delta.Counts = nil
		}
	}
	if counts.Unchecked || (scoped.Status == api.CodeScanStatusComplete && !counts.Known) {
		scoped.DetailsUnavailable = true
	}
	if withheld || folder.Inventory.Limited() {
		scoped.Error = ""
		scoped.FindingsByKind = scanbase.CountFindingsByKind(scoped.Findings)
		scoped.UnmappedCount = scanbase.CountUnmappedSAST(scoped.Findings)
		scoped.FindingsMerged = 0
	}
	if withheld || !counts.Known {
		// Never expose raw unscoped result JSON alongside narrowed or unverified data.
		scoped.Result = nil
	}
	return scoped, counts, withheld
}

// NarrowFixedFindings applies folder's compiled path policy to resolved
// findings so restricted callers never see fixed findings outside readable paths.
func (s CallerScope) NarrowFixedFindings(fixed []api.SecurityFinding, folder AuthorizedFolder) []api.SecurityFinding {
	if !s.Enforced || len(fixed) == 0 {
		return fixed
	}
	if folder.Inventory.Readable != nil {
		return folder.Inventory.Findings(fixed)
	}
	if folder.Inventory.Limited() {
		return nil
	}
	return fixed
}

func narrowGuidance(guidance []api.ScanGuidanceSummary, visibleFindings []api.SecurityFinding, inv scanfindings.InventoryScope, hadFindings bool) ([]api.ScanGuidanceSummary, bool) {
	visibleRules := make(map[string]bool, len(visibleFindings))
	for _, f := range visibleFindings {
		if f.RuleID != "" {
			visibleRules[f.RuleID] = true
		}
	}
	kept := make([]api.ScanGuidanceSummary, 0, len(guidance))
	dropped := false
	for _, g := range guidance {
		if g.File != "" && !inv.PathReadable(g.File) {
			dropped = true
			continue
		}
		if hadFindings && g.RuleID != "" && !visibleRules[g.RuleID] {
			dropped = true
			continue
		}
		kept = append(kept, g)
	}
	return kept, dropped
}

// ScopeFullPass narrows a full pass to only roots and members visible to this
// invocation using the same project, root, and incarnation identity rule as SQL
// (including legacy passes with no frozen roots). omitted is true when any root
// or member lies outside the scope.
func (s CallerScope) ScopeFullPass(pass scanbase.FullPass) (scanbase.FullPass, bool, map[string]AuthorizedFolder) {
	if !s.Enforced {
		return pass, false, nil
	}
	scoped := pass
	scoped.RequiredRoots = nil
	scoped.Members = nil
	omitted := false
	acceptedByPath := make(map[string]AuthorizedFolder, len(s.Folders))

	if len(pass.RequiredRoots) > 0 {
		for _, r := range pass.RequiredRoots {
			f, ok := s.FolderForPath(r.CanonicalPath)
			if !ok || !scanbase.RequiredRootMatchesScope(r, s.ProjectID, f.RootID, f.Incarnation) {
				omitted = true
				continue
			}
			scoped.RequiredRoots = append(scoped.RequiredRoots, r)
			acceptedByPath[normalizeScopePath(r.CanonicalPath)] = f
		}
	} else {
		// Legacy pass with no frozen required roots: match by folder path.
		for _, f := range s.Folders {
			acceptedByPath[normalizeScopePath(f.CanonicalPath)] = f
		}
	}

	for _, m := range pass.Members {
		canon := m.CanonicalPath
		if canon == "" {
			canon = pass.CanonicalPath
		}
		if _, ok := acceptedByPath[normalizeScopePath(canon)]; !ok {
			omitted = true
			continue
		}
		scoped.Members = append(scoped.Members, m)
	}
	return scoped, omitted, acceptedByPath
}

func coverageOfScopedScans(records []*api.CodeScan, requiredRoots []scanbase.RequiredRoot, omitted bool) api.ScanCoverageStatus {
	if omitted {
		return api.ScanCoveragePartial
	}
	for _, r := range requiredRoots {
		if len(r.MissingCategories) > 0 {
			return api.ScanCoveragePartial
		}
	}
	if len(records) == 0 {
		return ""
	}
	partial, bounded := false, false
	for _, rec := range records {
		if rec == nil {
			continue
		}
		switch rec.CoverageStatus {
		case api.ScanCoverageComplete:
		case api.ScanCoverageUnavailable:
			return api.ScanCoverageUnavailable
		case api.ScanCoveragePartial, "":
			partial = true
		case api.ScanCoverageBounded:
			bounded = true
		}
	}
	switch {
	case partial:
		return api.ScanCoveragePartial
	case bounded:
		return api.ScanCoverageBounded
	}
	return api.ScanCoverageComplete
}
