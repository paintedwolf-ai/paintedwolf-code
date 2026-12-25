package cadence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/pkg/api"
)

type fullPassAdmission struct {
	c *Service
}

// RequestFull joins a covering pass or widens an unstarted one; unnamed requests select all available scanners.
func (c *Service) RequestFull(ctx context.Context, projectDir string, scannerIDs []string, trigger api.ScanTrigger, bind scanbase.FullScanContext) (scanbase.FullPass, error) {
	if !configured(c) {
		return scanbase.FullPass{}, fmt.Errorf("scan cadence not configured")
	}
	if !securityOn(c) {
		return scanbase.FullPass{}, scanbase.ErrSecurityScannersOff
	}
	if !fullScanTrigger(trigger) {
		return scanbase.FullPass{}, fmt.Errorf("trigger %q cannot start a full pass", trigger)
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		return scanbase.FullPass{}, err
	}
	allPaths := []string{canonical}
	seenPaths := map[string]bool{canonical: true}
	for _, extra := range bind.AdditionalRootPaths {
		cp, cpErr := scanbase.CanonicalPath(extra)
		if cpErr != nil {
			return scanbase.FullPass{}, cpErr
		}
		if !seenPaths[cp] {
			seenPaths[cp] = true
			allPaths = append(allPaths, cp)
		}
	}
	admission := fullPassAdmission{c: c}
	c.mu.Lock()
	passID, err := admission.admitLocked(ctx, canonical, allPaths, scannerIDs, trigger, bind)
	if err == nil {
		// Bound before dispatch can start the pass, so its scans carry the binding.
		err = c.fullPasses.BindFullPassRequester(ctx, passID, bind)
	}
	c.mu.Unlock()
	if err != nil {
		return scanbase.FullPass{}, err
	}
	for _, cp := range allPaths {
		admission.preemptPathScans(ctx, cp, passID)
		(rootDispatcher{c: c}).dispatchRoot(ctx, cp)
	}
	pass, err := c.fullPasses.FullPass(ctx, passID)
	if err != nil {
		return scanbase.FullPass{}, err
	}
	if pass == nil {
		return scanbase.FullPass{}, fmt.Errorf("full pass %s was not recorded", passID)
	}
	return *pass, nil
}

func (f fullPassAdmission) resolveRequiredRoots(ctx context.Context, allPaths []string, bind scanbase.FullScanContext) ([]scanbase.RequiredRoot, error) {
	if len(bind.RequiredRoots) > 0 {
		roots := append([]scanbase.RequiredRoot(nil), bind.RequiredRoots...)
		for i := range roots {
			if roots[i].ProjectID == "" {
				roots[i].ProjectID = bind.ProjectID
			}
		}
		return scanbase.ValidateRequiredRoots(roots)
	}
	if len(allPaths) > 1 {
		if f.c.RootIdentity == nil {
			return nil, fmt.Errorf("multi-root pass requires root identity resolution")
		}
		roots := make([]scanbase.RequiredRoot, 0, len(allPaths))
		for _, cp := range allPaths {
			r, ok, err := f.c.RootIdentity(ctx, bind.ProjectID, cp)
			if err != nil {
				return nil, err
			}
			if !ok || r.RootID == "" {
				return nil, fmt.Errorf("cannot resolve root identity for %s in project %q", cp, bind.ProjectID)
			}
			if r.ProjectID == "" {
				r.ProjectID = bind.ProjectID
			}
			r.CanonicalPath = cp
			roots = append(roots, r)
		}
		return scanbase.ValidateRequiredRoots(roots)
	}
	canonical := allPaths[0]
	if f.c.RootIdentity != nil {
		r, ok, err := f.c.RootIdentity(ctx, bind.ProjectID, canonical)
		if err != nil {
			return nil, err
		}
		if ok && r.RootID != "" {
			if r.ProjectID == "" {
				r.ProjectID = bind.ProjectID
			}
			r.CanonicalPath = canonical
			return scanbase.ValidateRequiredRoots([]scanbase.RequiredRoot{r})
		}
	}
	return nil, nil
}

func (f fullPassAdmission) admitLocked(ctx context.Context, canonical string, allPaths []string, scannerIDs []string, trigger api.ScanTrigger, bind scanbase.FullScanContext) (string, error) {
	validatedRoots, err := f.resolveRequiredRoots(ctx, allPaths, bind)
	if err != nil {
		return "", err
	}
	series, err := seriesPlanner(f).syncLocked(ctx, canonical)
	if err != nil {
		return "", err
	}
	members, err := f.members(ctx, canonical, series, scannerIDs)
	if err != nil {
		return "", err
	}
	passes, err := f.c.fullPasses.FullPassesForPath(ctx, canonical)
	if err != nil {
		return "", err
	}
	// Only reuse an open pass whose frozen required-root obligation matches the
	// requested scope; never join an incompatible single-root or cross-project pass.
	if open := newestUnfinishedPass(passes); open != nil {
		openRoots, _, rErr := f.c.fullPasses.RequiredRootsForPass(ctx, open.ID)
		// A pass whose own roots are corrupt cannot be joined; a new one replaces it.
		if rErr != nil && !errors.Is(rErr, scanbase.ErrCorruptPassRoots) {
			return "", rErr
		}
		if rErr == nil && scanbase.RequiredRootsEqual(openRoots, validatedRoots) {
			if !passStarting(*open, series) && len(allPaths) == 1 {
				widened, err := f.c.fullPasses.WidenFullPass(ctx, open.ID, unionSorted(open.ScannerIDs(), members))
				if err != nil {
					return "", err
				}
				if widened {
					return open.ID, f.oweLocked(ctx, series, members, open.ID, trigger)
				}
			}
			if open.Covers(members) {
				return open.ID, nil
			}
		}
	}
	additional := make([]rootMembers, 0, len(allPaths)-1)
	for _, path := range allPaths[1:] {
		extra := rootMembers{}
		if extra.series, err = seriesPlanner(f).syncLocked(ctx, path); err != nil {
			return "", err
		}
		if extra.scanners, err = f.members(ctx, path, extra.series, scannerIDs); err != nil {
			return "", err
		}
		for i := range validatedRoots {
			if validatedRoots[i].CanonicalPath == path && !slices.Equal(extra.scanners, members) {
				validatedRoots[i].Scanners = extra.scanners
			}
		}
		additional = append(additional, extra)
	}
	startOrder, err := f.c.fullPasses.NextStartOrder(ctx)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	if err := f.c.fullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID:            id,
		CanonicalPath: canonical,
		Scanners:      members,
		Trigger:       trigger,
		RequestedAt:   nowUTC(f.c),
		RequiredRoots: validatedRoots,
		StartOrder:    startOrder,
	}); err != nil {
		return "", err
	}
	if err := f.oweLocked(ctx, series, members, id, trigger); err != nil {
		return "", err
	}
	// Link scanner work for every additional required root under the same pass ID.
	for _, extra := range additional {
		if err := f.oweLocked(ctx, extra.series, extra.scanners, id, trigger); err != nil {
			return "", err
		}
	}
	return id, nil
}

type rootMembers struct {
	series   []scanbase.SeriesRow
	scanners []string
}

// members validates named scanners or selects all runnable scanners when unnamed.
func (f fullPassAdmission) members(ctx context.Context, canonical string, series []scanbase.SeriesRow, scannerIDs []string) ([]string, error) {
	bySeries := make(map[string]scanbase.SeriesRow, len(series))
	for _, row := range series {
		bySeries[row.ScannerID] = row
	}
	named := scanbase.UniqueSortedStrings(scannerIDs)
	if len(named) > 0 {
		for _, id := range named {
			row, selected := bySeries[id]
			if !selected {
				return nil, &scancatalog.ErrInvalidScanEngineSelection{ScannerID: id, Reason: "not selected for this project"}
			}
			if _, err := f.resolveExecution(ctx, canonical, row); errors.Is(err, scanbase.ErrSelectionUnread) {
				return nil, err
			} else if err != nil {
				return nil, &scancatalog.ErrInvalidScanEngineSelection{ScannerID: id, Reason: err.Error()}
			}
		}
		return named, nil
	}
	members := make([]string, 0, len(series))
	for _, row := range series {
		if _, err := f.resolveExecution(ctx, canonical, row); errors.Is(err, scanbase.ErrSelectionUnread) {
			return nil, err
		} else if err == nil {
			members = append(members, row.ScannerID)
		}
	}
	if len(members) == 0 {
		return nil, scanbase.ErrNoScannerAvailable
	}
	return scanbase.UniqueSortedStrings(members), nil
}

func (f fullPassAdmission) oweLocked(ctx context.Context, series []scanbase.SeriesRow, members []string, passID string, trigger api.ScanTrigger) error {
	bySeries := make(map[string]scanbase.SeriesRow, len(series))
	for _, row := range series {
		bySeries[row.ScannerID] = row
	}
	planner := seriesPlanner(f)
	for _, id := range members {
		row := bySeries[id]
		if err := planner.requestFullLocked(ctx, &row, passID, trigger); err != nil {
			return err
		}
	}
	return nil
}

func (f fullPassAdmission) resolveExecution(ctx context.Context, canonical string, row scanbase.SeriesRow) (dispatchExecution, error) {
	contract, err := scanbase.SelectedScannerContract(ctx, f.c.Registry, canonical, row.ScannerID, row.Categories...)
	if err != nil {
		return dispatchExecution{}, err
	}
	manifest, fingerprint, err := scancatalog.ExecutionManifest(contract)
	if err != nil {
		return dispatchExecution{}, err
	}
	return dispatchExecution{Manifest: manifest, Fingerprint: fingerprint}, nil
}

func newestUnfinishedPass(passes []scanbase.FullPass) *scanbase.FullPass {
	for i := range passes {
		if !passes[i].Finished() {
			return &passes[i]
		}
	}
	return nil
}

// An in-flight dispatch fixes the pass's generation before its members start.
func passStarting(pass scanbase.FullPass, series []scanbase.SeriesRow) bool {
	if pass.Started() {
		return true
	}
	for _, row := range series {
		if row.DispatchPassID == pass.ID {
			return true
		}
	}
	return false
}

func fullScanTrigger(trigger api.ScanTrigger) bool {
	switch trigger {
	case api.ScanTriggerManual, api.ScanTriggerScanPack, api.ScanTriggerPhaseEnter:
		return true
	case api.ScanTriggerLandedChange, api.ScanTriggerWriteBurst, api.ScanTriggerAuthorityRefresh:
	}
	return false
}

// preemptPathScans stops proactive path-scoped scans superseded by the pass.
func (f fullPassAdmission) preemptPathScans(ctx context.Context, canonical, passID string) {
	if f.c.Preempt == nil {
		return
	}
	pass, err := f.c.fullPasses.FullPass(ctx, passID)
	if err != nil || pass == nil || !pass.StartedAt.IsZero() {
		return
	}
	members := make(map[string]bool, len(pass.Members))
	for _, m := range pass.Members {
		members[m.ScannerID] = true
	}
	open, err := f.c.reads.OpenScansForPath(ctx, canonical)
	if err != nil {
		slog.WarnContext(ctx, "list open scans for preemption", "path", canonical, "error", err)
		return
	}
	for _, s := range open {
		if members[s.ScannerID] && s.TargetKind == api.ScanTargetPaths && scanbase.ProactiveTrigger(s.Trigger) {
			f.c.Preempt(ctx, s.ID, "superseded by a full pass")
		}
	}
}
