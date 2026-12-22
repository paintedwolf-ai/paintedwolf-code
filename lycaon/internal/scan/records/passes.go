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
	if p.Passes != nil {
		passes, err := p.Passes.ListPassesForRoot(ctx, scope.RootID)
		if err != nil {
			return nil, err
		}
		out := append([]PassRecord(nil), passes...)
		sortPassesDesc(out)
		return out, nil
	}
	return p.synthesizePassesFromRuns(ctx, []RootScope{scope})
}

func (p *Provider) loadAllPasses(ctx context.Context, roots []RootScope) ([]PassRecord, error) {
	if p.Passes != nil {
		passes, err := p.Passes.ListAllPasses(ctx)
		if err != nil {
			return nil, err
		}
		out := append([]PassRecord(nil), passes...)
		sortPassesDesc(out)
		return out, nil
	}
	return p.synthesizePassesFromRuns(ctx, roots)
}

func (p *Provider) synthesizePassesFromRuns(ctx context.Context, roots []RootScope) ([]PassRecord, error) {
	if p.Coordinator == nil {
		return nil, nil
	}
	paths := make([]string, 0, len(roots))
	rootByPath := map[string]RootScope{}
	for _, r := range roots {
		if r.CanonicalPath != "" {
			paths = append(paths, r.CanonicalPath)
			rootByPath[r.CanonicalPath] = r
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	scans, err := p.Coordinator.List(ctx, paths, 500)
	if err != nil {
		return nil, err
	}
	type acc struct {
		pass     PassRecord
		roots    map[string]RequiredRoot
		allDone  bool
		allValid bool
	}
	byPass := map[string]*acc{}
	for _, s := range scans {
		passID := s.AssessmentID
		if passID == "" {
			continue
		}
		started := s.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		if s.StartedAt != nil && !s.StartedAt.IsZero() {
			started = s.StartedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		entry, ok := byPass[passID]
		if !ok {
			entry = &acc{
				pass:     PassRecord{PassID: passID, StartedAt: started},
				roots:    map[string]RequiredRoot{},
				allDone:  true,
				allValid: true,
			}
			byPass[passID] = entry
		}
		if started < entry.pass.StartedAt {
			entry.pass.StartedAt = started
		}
		if rs, found := rootByPath[s.CanonicalPath]; found && rs.RootID != "" {
			entry.roots[rs.RootID] = RequiredRoot{RootID: rs.RootID, Incarnation: rs.RootIncarnation}
		}
		if s.Status == api.CodeScanStatusPending || s.Status == api.CodeScanStatusRunning {
			entry.allDone = false
			entry.allValid = false
		} else if s.Status != api.CodeScanStatusComplete || s.CoverageStatus != api.ScanCoverageComplete {
			entry.allValid = false
		}
	}
	out := make([]PassRecord, 0, len(byPass))
	for _, entry := range byPass {
		reqRoots := make([]RequiredRoot, 0, len(entry.roots))
		for _, rr := range entry.roots {
			reqRoots = append(reqRoots, rr)
		}
		slices.SortFunc(reqRoots, func(a, b RequiredRoot) int { return cmp.Compare(a.RootID, b.RootID) })
		entry.pass.RequiredRoots = reqRoots
		if entry.allDone {
			entry.pass.State = "settled"
		} else {
			entry.pass.State = "running"
		}
		entry.pass.Complete = entry.allValid && len(reqRoots) > 0
		out = append(out, entry.pass)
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
// ordered started_at DESC, pass_id DESC. It never assembles an assessment from
// the newest scan_runs row of each root.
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
// started_at DESC, pass_id DESC.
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
// severity set (zero counts included), carrying no details, paths, or rules.
func (p *Provider) readScanStatus(ctx context.Context, roots []RootScope, _ recordrelations.Request) ([]recordrelations.ScanStatusRow, error) {
	passes, err := p.loadAllPasses(ctx, roots)
	if err != nil {
		return nil, err
	}
	if len(passes) == 0 {
		return nil, nil
	}
	var currentID, latestID string
	latestID = passes[0].PassID
	for _, pass := range passes {
		if pass.Complete {
			currentID = pass.PassID
			break
		}
	}
	countsByPass := map[string]map[string]int64{}
	if p.Coordinator != nil {
		paths := make([]string, 0, len(roots))
		for _, r := range roots {
			if r.CanonicalPath != "" {
				paths = append(paths, r.CanonicalPath)
			}
		}
		if len(paths) > 0 {
			scans, err := p.Coordinator.List(ctx, paths, 500)
			if err != nil {
				return nil, err
			}
			for _, s := range scans {
				if s.AssessmentID == "" || s.Status != api.CodeScanStatusComplete {
					continue
				}
				if countsByPass[s.AssessmentID] == nil {
					countsByPass[s.AssessmentID] = map[string]int64{}
				}
				if len(s.Findings) > 0 {
					for _, f := range s.Findings {
						if f.Properties != nil && f.Properties.Lycaon != nil && f.Properties.Lycaon.Disposition != "" && f.Properties.Lycaon.Disposition != api.FindingDispositionOpen {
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
