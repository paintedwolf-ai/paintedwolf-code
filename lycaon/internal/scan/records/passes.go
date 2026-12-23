package records

import (
	"cmp"
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func sortPassesDesc(passes []PassRecord) {
	slices.SortFunc(passes, func(a, b PassRecord) int {
		if c := cmp.Compare(b.StartedAt, a.StartedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.StartOrder, a.StartOrder); c != 0 {
			return c
		}
		return cmp.Compare(b.PassID, a.PassID)
	})
}

func encodeRequiredRoots(roots []RequiredRoot) string {
	if len(roots) == 0 {
		return "[]"
	}
	type logicalRoot struct {
		RootID      string `json:"root_id"`
		Incarnation string `json:"incarnation"`
	}
	projected := make([]logicalRoot, 0, len(roots))
	for _, r := range roots {
		projected = append(projected, logicalRoot{RootID: r.RootID, Incarnation: r.Incarnation})
	}
	raw, err := literaljson.Marshal(projected)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func (p *Provider) loadRootPasses(ctx context.Context, scope RootScope) ([]PassRecord, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" {
		return nil, nil
	}
	passes, err := p.Passes.ListPassesForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation)
	if err != nil {
		return nil, err
	}
	out := make([]PassRecord, 0, len(passes))
	for _, pass := range passes {
		if pass.ProjectID != scope.ProjectID {
			continue
		}
		if scope.RootIncarnation != "" {
			matchedInc := false
			for _, rr := range pass.RequiredRoots {
				if rr.RootID == scope.RootID && rr.Incarnation == scope.RootIncarnation {
					matchedInc = true
					break
				}
			}
			if !matchedInc {
				continue
			}
		}
		out = append(out, pass)
	}
	sortPassesDesc(out)
	return out, nil
}

func (p *Provider) readScanPasses(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanPassesRow, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, err
	}
	rows := make([]recordrelations.ScanPassesRow, 0, len(passes))
	for _, pass := range passes {
		rows = append(rows, recordrelations.ScanPassesRow{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      boolInt64(pass.Complete),
		})
	}
	return rows, nil
}

// readScanCurrentAssessment returns the latest pass with complete = 1,
// ordered started_at DESC, start_order DESC, pass_id DESC. It never assembles
// an assessment from the newest scan_runs row of each root.
func (p *Provider) readScanCurrentAssessment(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, pass := range passes {
		if !pass.Complete {
			continue
		}
		return []recordrelations.ScanCurrentAssessmentRow{{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      1,
		}}, nil
	}
	return nil, nil
}

// readScanLatestAttempt returns the newest pass in any state, ordered
// started_at DESC, start_order DESC, pass_id DESC.
func (p *Provider) readScanLatestAttempt(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanLatestAttemptRow, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, err
	}
	if len(passes) == 0 {
		return nil, nil
	}
	pass := passes[0]
	return []recordrelations.ScanLatestAttemptRow{{
		PassId:        pass.PassID,
		StartedAt:     pass.StartedAt,
		RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
		State:         pass.State,
		Complete:      boolInt64(pass.Complete),
	}}, nil
}

// readScanStatus returns session-level pass status and open/reopened counts by
// closed severity set (zero counts included), authorized by session and project
// authority independently of root mounting. Counts are computed per pass from
// the authoritative pass inventory (PassScans) rather than a capped scan page.
func (p *Provider) readScanStatus(ctx context.Context, scope SessionSummaryScope, _ recordrelations.Request) ([]recordrelations.ScanStatusRow, error) {
	if p.Passes == nil || !scope.Authorized || scope.ProjectID == "" {
		return nil, nil
	}
	allPasses, err := p.Passes.ListPassesForProject(ctx, scope.ProjectID)
	if err != nil {
		return nil, err
	}
	sortPassesDesc(allPasses)
	passes := make([]PassRecord, 0, len(allPasses))
	for _, pass := range allPasses {
		if pass.ProjectID == scope.ProjectID && len(pass.RequiredRoots) > 0 {
			passes = append(passes, pass)
		}
	}
	if len(passes) == 0 {
		return nil, nil
	}
	countsByPass := make(map[string]map[string]int64, len(passes))
	for _, pass := range passes {
		passScans, err := p.Passes.PassScans(ctx, pass.PassID)
		if err != nil {
			return nil, err
		}
		counts := map[string]int64{}
		for _, s := range passScans {
			if s.Status != api.CodeScanStatusComplete {
				continue
			}
			if len(s.Findings) > 0 {
				for _, f := range s.Findings {
					if f.Properties != nil && f.Properties.Lycaon != nil &&
						(f.Properties.Lycaon.Disposition == api.FindingDispositionFP ||
							f.Properties.Lycaon.Disposition == api.FindingDispositionAcceptedRisk) {
						continue
					}
					sev := normalizeSeverity(f.Level)
					counts[sev]++
				}
			} else {
				for lvl, n := range s.FindingsByLevel {
					sev := normalizeSeverity(api.FindingLevel(lvl))
					counts[sev] += int64(n)
				}
			}
		}
		countsByPass[pass.PassID] = counts
	}
	var currentID string
	latestID := passes[0].PassID
	for _, pass := range passes {
		if pass.Complete {
			currentID = pass.PassID
			break
		}
	}
	rows := make([]recordrelations.ScanStatusRow, 0, len(passes)*len(closedSeverities))
	for _, pass := range passes {
		counts := countsByPass[pass.PassID]
		for _, level := range closedSeverities {
			sev := string(level)
			rows = append(rows, recordrelations.ScanStatusRow{
				PassId:            pass.PassID,
				StartedAt:         pass.StartedAt,
				State:             pass.State,
				Complete:          boolInt64(pass.Complete),
				CurrentAssessment: boolInt64(pass.PassID == currentID),
				LatestAttempt:     boolInt64(pass.PassID == latestID),
				Severity:          sev,
				OpenCount:         counts[sev],
			})
		}
	}
	return rows, nil
}
