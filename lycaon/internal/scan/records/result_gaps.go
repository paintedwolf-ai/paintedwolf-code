package records

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every scanner a pass owes and every folder in reach has a result that covers
// it, or an answer about findings says that it has none.

// resultGaps reports the scans that still run, and the scanners whose work
// ended without a result that a later scan made good. owed stands in for scans
// that never began.
func resultGaps(subject string, scans, owed []api.CodeScan) []recordrelations.Incomplete {
	work := slices.Concat(scans, owed)
	unanswered := map[string]bool{}
	for _, s := range scanbase.UnrecoveredScans(work) {
		if !running(s) {
			unanswered[s.ScannerID] = true
		}
	}
	gaps := scanGap(recordrelations.ReasonSettling, subject, work, running)
	if len(unanswered) > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonNotCompleted, Subject: subject, Count: int64(len(unanswered))})
	}
	return gaps
}

// neverScannedGap reports a folder of which none of its scans covers more than
// single paths. Work that will cover it, or failed to, has its own gap.
func neverScannedGap(subject string, work []api.CodeScan) []recordrelations.Incomplete {
	if slices.ContainsFunc(work, func(s api.CodeScan) bool { return s.TargetKind != api.ScanTargetPaths }) {
		return nil
	}
	return notStartedGap(subject, 1)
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
	return append(resultGaps(subject, scans, owed), detailGaps(subject, withheld, scans)...)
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

// runOwedScans stands in for what the passes behind a workflow run's scans owe
// the folder and never began.
func (p *Provider) runOwedScans(ctx context.Context, scope RootScope, scans []api.CodeScan) ([]api.CodeScan, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, err
	}
	passes = slices.DeleteFunc(passes, func(pass scanbase.PassRecord) bool {
		return !slices.ContainsFunc(scans, func(s api.CodeScan) bool { return s.AssessmentID == pass.PassID })
	})
	return p.owedScans(ctx, scope, passes, scans)
}
