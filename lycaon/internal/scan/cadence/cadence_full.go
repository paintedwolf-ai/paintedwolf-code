package cadence

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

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
	var passID string
	var selectionUnread string
	var existingPass *scanbase.FullPass
	admit := func(admitCtx context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if workflowRunID := strings.TrimSpace(bind.WorkflowRunID); workflowRunID != "" && bind.WorkflowEntryID > 0 {
			existing, getErr := c.fullPasses.FullPassesForWorkflowEntry(admitCtx, workflowRunID, bind.WorkflowEntryID)
			if getErr != nil {
				return getErr
			}
			if len(existing) > 0 {
				p := existing[0]
				existingPass = &p
				return nil
			}
		}
		id, unread, admitErr := admission.admitLocked(admitCtx, canonical, allPaths, scannerIDs, trigger, bind)
		if admitErr != nil {
			return admitErr
		}
		// Bound before dispatch can start the pass, so its scans carry the binding.
		if bindErr := c.fullPasses.BindFullPassRequester(admitCtx, id, bind); bindErr != nil {
			return bindErr
		}
		passID = id
		selectionUnread = unread
		return nil
	}
	if bind.GuardAdmission != nil {
		allowed, guardErr := bind.GuardAdmission(ctx, admit)
		if guardErr != nil {
			return scanbase.FullPass{}, guardErr
		}
		if !allowed {
			return scanbase.FullPass{}, scanbase.ErrWorkflowAdmissionStale
		}
	} else if err := admit(ctx); err != nil {
		return scanbase.FullPass{}, err
	}
	if existingPass != nil {
		return *existingPass, nil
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
	pass.SelectionUnread = selectionUnread
	return *pass, nil
}

func (f fullPassAdmission) resolveRequiredRoots(ctx context.Context, allPaths []string, bind scanbase.FullScanContext) ([]scanbase.RequiredRoot, error) {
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

func (f fullPassAdmission) admitLocked(ctx context.Context, canonical string, allPaths []string, scannerIDs []string, trigger api.ScanTrigger, bind scanbase.FullScanContext) (string, string, error) {
	if bind.RequestID != "" {
		made, err := f.c.fullPasses.FullPass(ctx, bind.RequestID)
		if err != nil {
			return "", "", err
		}
		if made != nil {
			return made.ID, "", f.oweAgainLocked(ctx, canonical, *made, trigger)
		}
	}
	validatedRoots, err := f.resolveRequiredRoots(ctx, allPaths, bind)
	if err != nil {
		return "", "", err
	}
	series, syncErr := seriesPlanner(f).syncLocked(ctx, canonical)
	var unread *scancatalog.UnreadSelectionError
	selectionUnread := ""
	if len(series) > 0 && errors.As(syncErr, &unread) {
		selectionUnread = unread.Error()
		syncErr = nil
	}
	if syncErr != nil {
		return "", "", syncErr
	}
	members, primaryCovered, err := f.members(ctx, canonical, series, scannerIDs, bind.Categories)
	if err != nil {
		return "", "", err
	}
	additional := make([]rootMembers, 0, len(allPaths)-1)
	for _, path := range allPaths[1:] {
		extra := rootMembers{path: path}
		extraSeries, extraSyncErr := seriesPlanner(f).syncLocked(ctx, path)
		if len(extraSeries) > 0 && errors.As(extraSyncErr, &unread) {
			if selectionUnread == "" {
				selectionUnread = unread.Error()
			}
			extraSyncErr = nil
		}
		if extraSyncErr != nil {
			return "", "", extraSyncErr
		}
		extra.series = extraSeries
		if extra.scanners, extra.covered, err = f.members(ctx, path, extra.series, scannerIDs, bind.Categories); err != nil {
			return "", "", err
		}
		additional = append(additional, extra)
	}
	if len(scannerIDs) == 0 && len(bind.Categories) > 0 {
		anyCovered := map[api.ScanCategory]bool{}
		for _, c := range primaryCovered {
			anyCovered[c] = true
		}
		for _, extra := range additional {
			for _, c := range extra.covered {
				anyCovered[c] = true
			}
		}
		if len(anyCovered) == 0 {
			return "", "", fmt.Errorf("%w %v", scancatalog.ErrNoScannerForCategories, bind.Categories)
		}
		wantedCategories := make(map[api.ScanCategory]bool, len(bind.Categories))
		for _, c := range bind.Categories {
			wantedCategories[c] = true
		}
		setRootCoverage(validatedRoots, canonical, members, primaryCovered, wantedCategories)
		for _, extra := range additional {
			setRootCoverage(validatedRoots, extra.path, extra.scanners, extra.covered, wantedCategories)
		}
	} else {
		setRootScanners(validatedRoots, canonical, members)
		for _, extra := range additional {
			setRootScanners(validatedRoots, extra.path, extra.scanners)
		}
	}
	wanted := scanbase.PassTargets(canonical, members, validatedRoots)
	passes, err := f.c.fullPasses.FullPassesForPath(ctx, canonical)
	if err != nil {
		return "", "", err
	}
	// Only reuse an open pass whose frozen required-root obligation matches the
	// requested scope; never join an incompatible single-root or cross-project pass.
	if open := newestUnfinishedPass(passes); open != nil {
		openRoots, _, rErr := f.c.fullPasses.RequiredRootsForPass(ctx, open.ID)
		// A pass whose own roots are corrupt cannot be joined; a new one replaces it.
		if rErr != nil && !errors.Is(rErr, scanbase.ErrCorruptPassRoots) {
			return "", "", rErr
		}
		if rErr == nil && scanbase.RequiredRootsEqual(openRoots, validatedRoots) {
			if !passStarting(*open, series) && len(allPaths) == 1 && canWidenPass(*open, series, members) {
				widenedScanners := unionSorted(open.ScannerIDs(), members)
				widenedRoots := widenRequiredRoots(openRoots, widenedScanners)
				widened, err := f.c.fullPasses.WidenFullPass(ctx, open.ID, widenedScanners, widenedRoots)
				if err != nil {
					return "", "", err
				}
				if widened {
					return open.ID, selectionUnread, f.oweLocked(ctx, series, members, open.ID, trigger)
				}
			}
			if scanbase.PassServesRequest(openRoots, validatedRoots) && open.Covers(wanted) {
				return open.ID, selectionUnread, nil
			}
		}
	}
	startOrder, err := f.c.fullPasses.NextStartOrder(ctx)
	if err != nil {
		return "", "", err
	}
	id := cmp.Or(bind.RequestID, uuid.NewString())
	if err := f.c.fullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID:            id,
		CanonicalPath: canonical,
		Scanners:      members,
		Trigger:       trigger,
		RequestedAt:   nowUTC(f.c),
		RequiredRoots: validatedRoots,
		StartOrder:    startOrder,
	}); err != nil {
		return "", "", err
	}
	if err := f.oweLocked(ctx, series, members, id, trigger); err != nil {
		return "", "", err
	}
	// Link scanner work for every additional required root under the same pass ID.
	for _, extra := range additional {
		if err := f.oweLocked(ctx, extra.series, extra.scanners, id, trigger); err != nil {
			return "", "", err
		}
	}
	return id, selectionUnread, nil
}

type rootMembers struct {
	path     string
	series   []scanbase.SeriesRow
	scanners []string
	covered  []api.ScanCategory
}

func setRootCoverage(roots []scanbase.RequiredRoot, path string, scanners []string, covered []api.ScanCategory, anyCovered map[api.ScanCategory]bool) {
	coveredSet := make(map[api.ScanCategory]bool, len(covered))
	for _, c := range covered {
		coveredSet[c] = true
	}
	var missing []api.ScanCategory
	for c := range anyCovered {
		if !coveredSet[c] {
			missing = append(missing, c)
		}
	}
	slices.Sort(missing)
	for i := range roots {
		if roots[i].CanonicalPath != path {
			continue
		}
		roots[i].MissingCategories = missing
		roots[i].Scanners = rootScannerList(scanners)
	}
}

func setRootScanners(roots []scanbase.RequiredRoot, path string, scanners []string) {
	for i := range roots {
		if roots[i].CanonicalPath != path {
			continue
		}
		roots[i].Scanners = rootScannerList(scanners)
	}
}

func rootScannerList(scanners []string) []string {
	out := scanbase.UniqueSortedStrings(scanners)
	if out == nil {
		return []string{}
	}
	return out
}

func widenRequiredRoots(openRoots []scanbase.RequiredRoot, widenedScanners []string) []scanbase.RequiredRoot {
	if len(openRoots) == 0 {
		return nil
	}
	out := slices.Clone(openRoots)
	out[0].Scanners = rootScannerList(unionSorted(out[0].Scanners, widenedScanners))
	return out
}

// members validates named scanners, selects a folder's runnable scanners for
// categories, or selects all runnable scanners when unnamed.
func (f fullPassAdmission) members(ctx context.Context, canonical string, series []scanbase.SeriesRow, scannerIDs []string, categories []api.ScanCategory) ([]string, []api.ScanCategory, error) {
	bySeries := make(map[string]scanbase.SeriesRow, len(series))
	for _, row := range series {
		bySeries[row.ScannerID] = row
	}
	named := scanbase.UniqueSortedStrings(scannerIDs)
	if len(named) > 0 {
		for _, id := range named {
			row, selected := bySeries[id]
			if !selected {
				var unread *scancatalog.UnreadSelectionError
				if _, err := f.resolveExecution(ctx, canonical, scanbase.SeriesRow{ScannerID: id}); errors.As(err, &unread) {
					return nil, nil, unread
				}
				return nil, nil, &scancatalog.ErrInvalidScanEngineSelection{ScannerID: id, Reason: "not selected for this project"}
			}
			if _, err := f.resolveExecution(ctx, canonical, row); err != nil {
				var unread *scancatalog.UnreadSelectionError
				if errors.As(err, &unread) {
					return nil, nil, unread
				}
				return nil, nil, &scancatalog.ErrInvalidScanEngineSelection{ScannerID: id, Reason: err.Error()}
			}
		}
		return named, nil, nil
	}
	if len(categories) > 0 {
		if len(series) == 0 {
			return nil, nil, scanbase.ErrSelectionUnread
		}
		want := make(map[api.ScanCategory]bool, len(categories))
		for _, c := range categories {
			want[c] = true
		}
		members := make([]string, 0, len(series))
		coveredSet := make(map[api.ScanCategory]bool, len(categories))
		for _, row := range series {
			var matched []api.ScanCategory
			for _, c := range row.Categories {
				if want[c] {
					matched = append(matched, c)
				}
			}
			if len(matched) == 0 {
				continue
			}
			if _, err := f.resolveExecution(ctx, canonical, row); err == nil {
				members = append(members, row.ScannerID)
				for _, c := range matched {
					coveredSet[c] = true
				}
			}
		}
		covered := make([]api.ScanCategory, 0, len(coveredSet))
		for c := range coveredSet {
			covered = append(covered, c)
		}
		slices.Sort(covered)
		return scanbase.UniqueSortedStrings(members), covered, nil
	}
	members := make([]string, 0, len(series))
	var unread *scancatalog.UnreadSelectionError
	for _, row := range series {
		_, err := f.resolveExecution(ctx, canonical, row)
		if err == nil {
			members = append(members, row.ScannerID)
		} else {
			errors.As(err, &unread)
		}
	}
	if len(members) == 0 {
		if unread != nil {
			return nil, nil, unread
		}
		return nil, nil, scanbase.ErrNoScannerAvailable
	}
	return scanbase.UniqueSortedStrings(members), nil, nil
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

// oweAgainLocked asks for the members that nothing was recorded for when the
// first request for an unstarted pass was cut short.
func (f fullPassAdmission) oweAgainLocked(ctx context.Context, canonical string, pass scanbase.FullPass, trigger api.ScanTrigger) error {
	if pass.Started() {
		return nil
	}
	var members []string
	for _, member := range pass.Members {
		if member.Phase == api.FullPassMemberNotStarted {
			members = append(members, member.ScannerID)
		}
	}
	if len(members) == 0 {
		return nil
	}
	series, err := keepStoredWhenUnread(seriesPlanner(f).syncLocked(ctx, canonical))
	if err != nil {
		return err
	}
	unasked := len(members)
	members = slices.DeleteFunc(members, func(id string) bool {
		return !slices.ContainsFunc(series, func(row scanbase.SeriesRow) bool { return row.ScannerID == id })
	})
	if len(members) == 0 && unasked == len(pass.Members) {
		// The pass would settle without one scan.
		return scanbase.ErrNoScannerAvailable
	}
	return f.oweLocked(ctx, series, members, pass.ID, trigger)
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

// canWidenPass reports whether an unstarted single-folder pass still owes or
// already scanned every existing member and can be owed by every requested scanner.
func canWidenPass(pass scanbase.FullPass, series []scanbase.SeriesRow, members []string) bool {
	if slices.ContainsFunc(pass.Members, func(m scanbase.FullPassMember) bool {
		return m.Phase == api.FullPassMemberNotStarted
	}) {
		return false
	}
	byScanner := make(map[string]scanbase.SeriesRow, len(series))
	for _, row := range series {
		byScanner[row.ScannerID] = row
	}
	for _, scannerID := range members {
		row, ok := byScanner[scannerID]
		if !ok {
			return false
		}
		if row.DesiredPassID != pass.ID && row.DispatchPassID != pass.ID && pass.StartOrder < row.OwesFromOrder {
			return false
		}
	}
	return true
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
		if m.CanonicalPath == "" || m.CanonicalPath == canonical {
			members[m.ScannerID] = true
		}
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
