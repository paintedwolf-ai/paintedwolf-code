package records

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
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
	raw, err := json.Marshal(roots)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func (p *Provider) loadRootPasses(ctx context.Context, scope RootScope) ([]PassRecord, error) {
	if p.Passes == nil {
		return nil, nil
	}
	passes, err := p.Passes.ListPassesForRoot(ctx, scope.RootID)
	if err != nil {
		return nil, err
	}
	out := append([]PassRecord(nil), passes...)
	sortPassesDesc(out)
	return out, nil
}

func (p *Provider) loadAllPasses(ctx context.Context) ([]PassRecord, error) {
	if p.Passes == nil {
		return nil, nil
	}
	passes, err := p.Passes.ListAllPasses(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]PassRecord(nil), passes...)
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

// readScanStatus returns session-level pass status and open counts by closed
// severity set (zero counts included), scoped strictly to passes whose frozen
// required roots are all accessible to this session. Passes belonging to other
// projects or with inaccessible/withheld roots are excluded rather than
// emitting false zeros.
func (p *Provider) readScanStatus(ctx context.Context, roots []RootScope, _ recordrelations.Request) ([]recordrelations.ScanStatusRow, error) {
	accessibleByID := make(map[string]RootScope, len(roots))
	paths := make([]string, 0, len(roots))
	seenPaths := make(map[string]bool, len(roots))
	for _, r := range roots {
		if r.RootID == "" || r.CanonicalPath == "" || r.Withheld || r.Partial {
			continue
		}
		accessibleByID[r.RootID] = r
		if !seenPaths[r.CanonicalPath] {
			seenPaths[r.CanonicalPath] = true
			paths = append(paths, r.CanonicalPath)
		}
	}
	if len(accessibleByID) == 0 {
		return nil, nil
	}
	allPasses, err := p.loadAllPasses(ctx)
	if err != nil {
		return nil, err
	}
	if len(allPasses) == 0 {
		return nil, nil
	}
	countsByPass := map[string]map[string]int64{}
	scansByPass := map[string]bool{}
	if p.Coordinator != nil && len(paths) > 0 {
		scans, err := p.Coordinator.List(ctx, paths, 500)
		if err != nil {
			return nil, err
		}
		for _, s := range scans {
			if s.AssessmentID == "" {
				continue
			}
			scansByPass[s.AssessmentID] = true
			if s.Status != api.CodeScanStatusComplete {
				continue
			}
			if countsByPass[s.AssessmentID] == nil {
				countsByPass[s.AssessmentID] = map[string]int64{}
			}
			if len(s.Findings) > 0 {
				for _, f := range s.Findings {
					if f.Properties != nil && f.Properties.Lycaon != nil && (f.Properties.Lycaon.Disposition == api.FindingDispositionFP || f.Properties.Lycaon.Disposition == api.FindingDispositionAcceptedRisk) {
						continue
					}
					sev := normalizeSeverity(f.Level)
					countsByPass[s.AssessmentID][sev]++
				}
			} else {
				for lvl, n := range s.FindingsByLevel {
					sev := normalizeSeverity(api.FindingLevel(lvl))
					countsByPass[s.AssessmentID][sev] += int64(n)
				}
			}
		}
	}
	passes := make([]PassRecord, 0, len(allPasses))
	for _, pass := range allPasses {
		if len(pass.RequiredRoots) == 0 {
			if !scansByPass[pass.PassID] {
				continue
			}
			passes = append(passes, pass)
			continue
		}
		allAccessible := true
		for _, req := range pass.RequiredRoots {
			scope, ok := accessibleByID[req.RootID]
			if !ok {
				allAccessible = false
				break
			}
			if scope.RootIncarnation != "" && req.Incarnation != "" && scope.RootIncarnation != req.Incarnation {
				allAccessible = false
				break
			}
		}
		if allAccessible {
			passes = append(passes, pass)
		}
	}
	if len(passes) == 0 {
		return nil, nil
	}
	var currentID string
	latestID := passes[0].PassID
	for _, pass := range passes {
		if pass.Complete {
			currentID = pass.PassID
			break
		}
	}
	rows := make([]recordrelations.ScanStatusRow, 0, len(passes)*len(ClosedSeverities))
	for _, pass := range passes {
		counts := countsByPass[pass.PassID]
		for _, sev := range ClosedSeverities {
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
