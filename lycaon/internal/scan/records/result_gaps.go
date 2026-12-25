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
func (p *Provider) folderGaps(ctx context.Context, scope RootScope, passes []scanbase.PassRecord, scans []api.CodeScan, cut bool) ([]recordrelations.Incomplete, error) {
	work, err := p.owedWork(ctx, scope, passes, scans)
	if err != nil {
		return nil, err
	}
	gaps := resultGaps(scope.RootID, work)
	if !cut && !coversFolder(work) {
		gaps = append(gaps, notStartedGap(scope.RootID, 1)...)
	}
	return gaps, nil
}

// runGaps reports what the answer about a workflow run's scans lacks: what the
// passes these scans answer did not establish. A run that did not scan the
// folder as a whole rests on the folder's own scans.
func (p *Provider) runGaps(ctx context.Context, scope RootScope, cache *statementScopeCache, scans []api.CodeScan) ([]recordrelations.Incomplete, error) {
	passes, _, err := p.statementPasses(ctx, scope, cache)
	if err != nil {
		return nil, err
	}
	own, scans, err := p.passWork(ctx, scope, passes, scans)
	if err != nil {
		return nil, err
	}
	work, err := p.owedWork(ctx, scope, own, scans)
	if err != nil {
		return nil, err
	}
	gaps := resultGaps(scope.RootID, work)
	if coversFolder(work) {
		return gaps, nil
	}
	recorded, cut, err := p.listRootScans(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	folder, err := p.folderGaps(ctx, scope, passes, recorded, len(cut) > 0)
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

// passWork returns the folder's passes that the scans answer, and all scans of
// these passes. Each scan names the newest pass it answers, as in the folder's
// listing, and none when it ran outside every pass.
func (p *Provider) passWork(ctx context.Context, scope RootScope, passes []scanbase.PassRecord, scans []api.CodeScan) ([]scanbase.PassRecord, []api.CodeScan, error) {
	if len(passes) == 0 {
		return nil, scans, nil
	}
	answered := func(s api.CodeScan) ([]scanbase.PassRecord, error) {
		ids, err := p.Passes.PassIDsForScan(ctx, s.ID)
		return slices.DeleteFunc(slices.Clone(passes), func(pass scanbase.PassRecord) bool { return !slices.Contains(ids, pass.PassID) }), err
	}
	work := slices.Clone(scans)
	var own []scanbase.PassRecord
	for _, s := range scans {
		answers, err := answered(s)
		if err != nil {
			return nil, nil, err
		}
		for _, pass := range answers {
			if slices.ContainsFunc(own, func(known scanbase.PassRecord) bool { return known.PassID == pass.PassID }) {
				continue
			}
			own = append(own, pass)
			recorded, err := p.Passes.PassScans(ctx, pass.PassID)
			if err != nil {
				return nil, nil, err
			}
			recorded, _ = scanfindings.InventoryScope{RootPath: scope.CanonicalPath}.Scans(recorded)
			for _, other := range recorded {
				if !slices.ContainsFunc(work, func(known api.CodeScan) bool { return known.ID == other.ID }) {
					work = append(work, other)
				}
			}
		}
	}
	for i := range work {
		answers, err := answered(work[i])
		if err != nil {
			return nil, nil, err
		}
		work[i].AssessmentID = ""
		if len(answers) > 0 {
			work[i].AssessmentID = answers[0].PassID
		}
	}
	return own, work, nil
}

// owedWork is what today's answer about the folder rests on: its scans, dated
// by when a pass last confirmed them, and what the passes owe it and never
// began. A scanner that is no longer selected owes nothing.
func (p *Provider) owedWork(ctx context.Context, scope RootScope, passes []scanbase.PassRecord, scans []api.CodeScan) ([]api.CodeScan, error) {
	confirmed := slices.Clone(scans)
	for i, s := range confirmed {
		at := slices.IndexFunc(passes, func(pass scanbase.PassRecord) bool { return pass.PassID == s.AssessmentID })
		if at < 0 {
			continue
		}
		var err error
		if confirmed[i], err = passes[at].Confirm(s); err != nil {
			return nil, err
		}
	}
	owed, err := p.owedScans(ctx, scope, passes, confirmed)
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
	return append(scanGap(recordrelations.ReasonNotRetained, subject, scans, countsUnchecked), withheldGap(subject, withheld)...)
}

// scanGaps reports everything an answer about these scans' findings lacks.
func scanGaps(subject string, withheld bool, scans, owed []api.CodeScan) []recordrelations.Incomplete {
	return append(resultGaps(subject, slices.Concat(scans, owed)), detailGaps(subject, withheld, scans)...)
}

// owedScans stands in for what the passes owe the folder and never began,
// except where one of its scans has since covered it.
func (p *Provider) owedScans(ctx context.Context, scope RootScope, passes []scanbase.PassRecord, scans []api.CodeScan) ([]api.CodeScan, error) {
	var out []api.CodeScan
	for _, pass := range passes {
		listed := slices.DeleteFunc(slices.Clone(scans), func(s api.CodeScan) bool { return s.AssessmentID != pass.PassID })
		owed, err := pass.OwedScans(scope.RootID, listed)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(scanbase.UnrecoveredScans(slices.Concat(scans, owed)), neverBegan) {
			continue
		}
		// A scan is listed under one pass and may answer several.
		own, err := p.Passes.PassScans(ctx, pass.PassID)
		if err != nil {
			return nil, err
		}
		own, _ = scanfindings.InventoryScope{RootPath: scope.CanonicalPath}.Scans(own)
		if owed, err = pass.OwedScans(scope.RootID, own); err != nil {
			return nil, err
		}
		out = append(out, owed...)
	}
	return out, nil
}

func neverBegan(s api.CodeScan) bool { return s.ID == "" }
