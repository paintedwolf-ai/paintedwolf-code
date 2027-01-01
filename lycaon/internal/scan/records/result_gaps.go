package records

import (
	"context"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every scanner a pass owes and every folder in reach has a result that covers
// it, or an answer about findings says that it has none.

// resultGaps reports the scans that still run, and the scanners whose work
// ended without a result that a later scan made good.
func resultGaps(subject string, work []api.CodeScan) []recordrelations.Incomplete {
	unanswered := map[string]bool{}
	for _, s := range scanbase.UnrecoveredScans(work) {
		if !running(s) {
			unanswered[s.ScannerID] = true
		}
	}
	return append(scanGap(recordrelations.ReasonSettling, subject, work, running), notCompletedGap(subject, int64(len(unanswered)))...)
}

func notCompletedGap(subject string, count int64) []recordrelations.Incomplete {
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonNotCompleted, Subject: subject, Count: count}}
}

// folderGaps reports what the answer about a whole folder lacks, given its
// scans. cut says that the listing may lack the scan of the whole folder.
func (p *Provider) folderGaps(ctx context.Context, view PassReadSession, scope RootScope, passes []scanbase.PassWithScans, scans []api.CodeScan, cut bool) ([]recordrelations.Incomplete, error) {
	work, err := p.owedWork(ctx, view, scope, passes, scans)
	if err != nil {
		return nil, err
	}
	gaps := resultGaps(scope.RootID, work)
	// What an unread pass found or owes matters until a later one is complete.
	latest := passes
	if i := slices.IndexFunc(passes, func(item scanbase.PassWithScans) bool { return item.Pass.Complete }); i >= 0 {
		latest = passes[:i]
	}
	unread := false
	for _, item := range latest {
		if item.Unread() {
			unread = true
			gaps = append(gaps, unreadableGap(item)...)
		}
	}
	if !cut && !unread && !coversFolder(work) {
		gaps = append(gaps, notStartedGap(scope.RootID, 1)...)
	}
	return gaps, nil
}

// runGaps reports what the answer about a workflow run's scans lacks: what the
// passes these scans answer did not establish. A run that did not scan the
// folder as a whole rests on the folder's own scans.
func (p *Provider) runGaps(ctx context.Context, view PassReadSession, scope RootScope, run runPasses) ([]recordrelations.Incomplete, error) {
	work, err := p.owedWork(ctx, view, scope, run.own, run.scans)
	if err != nil {
		return nil, err
	}
	gaps := resultGaps(scope.RootID, work)
	if coversFolder(work) {
		return gaps, nil
	}
	var cut []recordrelations.Incomplete
	if run.folderTruncated {
		cut = []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: scope.RootID, Count: 1}}
	}
	folder, err := p.folderGaps(ctx, view, scope, run.folder, run.folderScans, run.folderTruncated)
	if err != nil {
		return nil, err
	}
	for _, gap := range append(cut, folder...) {
		if !slices.ContainsFunc(gaps, func(g recordrelations.Incomplete) bool { return g.Reason == gap.Reason }) {
			gaps = append(gaps, gap)
		}
	}
	return gaps, nil
}

// runPasses are the passes that a workflow run's scans of one folder answer.
type runPasses struct {
	// folder holds every pass of the folder and own those of the run's scans,
	// newest first.
	folder, own []scanbase.PassWithScans
	// folderScans and folderTruncated are the folder's bounded scan listing
	// from the same snapshot as folder.
	folderScans     []api.CodeScan
	folderTruncated bool
	// scans holds the run's scans and all others of its own passes. Each names
	// the newest pass it answers, as in the folder's listing, and none when it
	// ran outside every pass.
	scans []api.CodeScan
}

// newestPassID is empty when no pass holds a scan of the run.
func (r runPasses) newestPassID() string {
	if len(r.own) == 0 {
		return ""
	}
	return r.own[0].Pass.PassID
}

func (p *Provider) runPasses(ctx context.Context, view PassReadSession, scope RootScope, scans []api.CodeScan) (runPasses, error) {
	folderScans, truncated, err := p.listScopedScans(ctx, view, scope, false)
	if err != nil {
		return runPasses{scans: scans}, err
	}
	passes, err := p.loadScopedPasses(ctx, view, scope)
	if err != nil || len(passes) == 0 {
		return runPasses{scans: scans, folderScans: folderScans, folderTruncated: truncated}, err
	}
	byScan := make(map[string][]scanbase.PassWithScans)
	for _, item := range passes {
		for _, sc := range item.Scans {
			byScan[sc.ID] = append(byScan[sc.ID], item)
		}
	}
	ownIDs := map[string]bool{}
	for _, s := range scans {
		for _, item := range byScan[s.ID] {
			ownIDs[item.Pass.PassID] = true
		}
	}
	run := runPasses{
		folder:          passes,
		folderScans:     folderScans,
		folderTruncated: truncated,
		scans:           slices.Clone(scans),
	}
	for _, item := range passes {
		if !ownIDs[item.Pass.PassID] {
			continue
		}
		run.own = append(run.own, item)
		recorded, _ := scanfindings.InventoryScope{RootPath: scope.CanonicalPath}.Scans(item.Scans)
		for _, other := range recorded {
			if !slices.ContainsFunc(run.scans, func(known api.CodeScan) bool { return known.ID == other.ID }) {
				run.scans = append(run.scans, other)
			}
		}
	}
	for i := range run.scans {
		answers := byScan[run.scans[i].ID]
		run.scans[i].AssessmentID = ""
		if len(answers) > 0 {
			run.scans[i].AssessmentID = answers[0].Pass.PassID
		}
	}
	return run, nil
}

// owedWork is what today's answer about the folder rests on: its scans, dated
// by when a pass last confirmed them, and what the passes owe it and never
// began. A scanner that is no longer selected owes nothing.
func (p *Provider) owedWork(ctx context.Context, view PassReadSession, scope RootScope, passes []scanbase.PassWithScans, scans []api.CodeScan) ([]api.CodeScan, error) {
	confirmed, err := p.withReplacements(ctx, view, scope, scans)
	if err != nil {
		return nil, err
	}
	for i, s := range confirmed {
		at := slices.IndexFunc(passes, func(item scanbase.PassWithScans) bool { return item.Pass.PassID == s.AssessmentID })
		if at < 0 || passes[at].Unread() {
			continue
		}
		if confirmed[i], err = passes[at].Pass.Confirm(s); err != nil {
			return nil, err
		}
	}
	owed, err := p.owedScans(scope, passes, confirmed)
	if err != nil {
		return nil, err
	}
	work := slices.Concat(confirmed, owed)
	if p.Selected == nil || len(scanbase.UnrecoveredScans(work)) == 0 {
		return work, nil
	}
	selected, err := p.Selected(ctx, scope.CanonicalPath)
	if err != nil {
		slog.WarnContext(ctx, "scan gaps: selected scanners unread, so every gap stays", "root_id", scope.RootID, "error", err)
		return work, nil
	}
	return slices.DeleteFunc(work, func(s api.CodeScan) bool {
		underway := running(s) && !neverBegan(s)
		return s.Status != api.CodeScanStatusComplete && !underway && !slices.Contains(selected, s.ScannerID)
	}), nil
}

// withReplacements adds the scans that answer for replaced ones and that a cut
// listing or a single scan's lacks. One outside the reader's reach stays out.
func (p *Provider) withReplacements(ctx context.Context, view PassReadSession, scope RootScope, scans []api.CodeScan) ([]api.CodeScan, error) {
	return scanbase.WithReplacements(scans, func(id string) (*api.CodeScan, error) { return p.loadScopedScanByID(ctx, view, scope, id) })
}

// coversFolder reports that some of the work covers more than single paths, or
// is to. Work that failed to has its own gap.
func coversFolder(work []api.CodeScan) bool {
	return slices.ContainsFunc(work, func(s api.CodeScan) bool { return s.TargetKind != api.ScanTargetPaths })
}

func notStartedGap(subject string, count int64) []recordrelations.Incomplete {
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonNotStarted, Subject: subject, Count: count}}
}

// detailGaps reports findings that are no longer kept, and those the reader may
// not see.
func detailGaps(subject string, withheld bool, scans []api.CodeScan) []recordrelations.Incomplete {
	unchecked := func(s api.CodeScan) bool { return scanfindings.InventoryScope{}.Counts(s).Unchecked }
	return append(scanGap(recordrelations.ReasonNotRetained, subject, scans, unchecked), withheldGap(subject, withheld)...)
}

// scanGaps reports everything an answer about these scans' findings lacks.
func scanGaps(subject string, withheld bool, scans, owed []api.CodeScan) []recordrelations.Incomplete {
	return append(resultGaps(subject, slices.Concat(scans, owed)), detailGaps(subject, withheld, scans)...)
}

// owedScans stands in for what the passes owe the folder and never began,
// except where one of its scans has since covered it.
func (p *Provider) owedScans(scope RootScope, passes []scanbase.PassWithScans, scans []api.CodeScan) ([]api.CodeScan, error) {
	var out []api.CodeScan
	for _, item := range passes {
		listed := slices.DeleteFunc(slices.Clone(scans), func(s api.CodeScan) bool { return s.AssessmentID != item.Pass.PassID })
		owed, err := item.Pass.OwedScans(scope.RootID, listed)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(scanbase.UnrecoveredScans(slices.Concat(scans, owed)), neverBegan) {
			continue
		}
		// A scan is listed under one pass and may answer several.
		own, _ := scanfindings.InventoryScope{RootPath: scope.CanonicalPath}.Scans(item.Scans)
		if owed, err = item.Pass.OwedScans(scope.RootID, own); err != nil {
			return nil, err
		}
		out = append(out, owed...)
	}
	return out, nil
}

func neverBegan(s api.CodeScan) bool { return s.ID == "" }
