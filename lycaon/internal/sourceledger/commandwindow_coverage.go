package sourceledger

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// Keep a count for boundaries beyond the display limit.
const maxCoverageBoundaries = 64

// CoverageBoundary names an unobserved subtree relative to the covered folder.
type CoverageBoundary struct {
	Path   string                         `json:"path"`
	Reason api.SourceWindowBoundaryReason `json:"reason"`
}

// FolderCoverage is how much of one folder a window compared.
type FolderCoverage struct {
	RootID string
	// Path is empty for an entire attached root and relative to RootID otherwise.
	Path string
	// Folder is the folder's host path.
	Folder            string
	State             api.SourceWindowCoverage
	Reason            api.SourceWindowGapReason
	Boundaries        []CoverageBoundary
	OmittedBoundaries int
}

func (f FolderCoverage) ActivityFact(folder string) api.CommandFolderCoverage {
	out := api.CommandFolderCoverage{Folder: folder, Coverage: f.State, Reason: f.Reason, OmittedBoundaries: f.OmittedBoundaries}
	for _, boundary := range f.Boundaries {
		out.Boundaries = append(out.Boundaries, api.SourceWindowBoundary{Path: boundary.Path, Reason: boundary.Reason})
	}
	return out
}

func notObserved(rootID, path, folder string, reason api.SourceWindowGapReason) FolderCoverage {
	return FolderCoverage{RootID: rootID, Path: path, Folder: folder, State: api.SourceWindowCoverageNotObserved, Reason: reason}
}

func gapReason(err error, expired, otherwise api.SourceWindowGapReason) api.SourceWindowGapReason {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return expired
	case errors.Is(err, context.Canceled):
		return api.SourceWindowGapCanceled
	default:
		return otherwise
	}
}

// Intentional omissions belong to another observation or fall outside source history.
func observedCoverage(rootID, path, folder string, boundaries []sourcesnapshot.Boundary) FolderCoverage {
	out := FolderCoverage{RootID: rootID, Path: path, Folder: folder, State: api.SourceWindowCoverageComplete}
	for _, boundary := range boundaries {
		if boundary.Reason == sandbox.BoundaryScope && boundary.Detail == sourcescope.ReasonOmitted {
			continue
		}
		out.State = api.SourceWindowCoveragePartial
		if len(out.Boundaries) == maxCoverageBoundaries {
			out.OmittedBoundaries++
			continue
		}
		out.Boundaries = append(out.Boundaries, CoverageBoundary{Path: boundary.Path, Reason: api.SourceWindowBoundaryReason(boundary.Reason)})
	}
	return out
}

func (w *openCommandWindow) attachedCoverage(passErr error) []FolderCoverage {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]FolderCoverage, 0, len(w.roots))
	for _, root := range w.roots {
		switch {
		case w.noBaseline:
			out = append(out, notObserved(root.ID, "", root.Path, api.SourceWindowGapBaselineIncomplete))
		case passErr != nil:
			out = append(out, notObserved(root.ID, "", root.Path, gapReason(passErr, api.SourceWindowGapTimeBudget, api.SourceWindowGapSettlementFailed)))
		default:
			var boundaries []sourcesnapshot.Boundary
			for _, boundary := range w.attachedBoundaries {
				if cleanRootPath(boundary.RootPath) == cleanRootPath(root.Path) {
					boundaries = append(boundaries, boundary)
				}
			}
			out = append(out, observedCoverage(root.ID, "", root.Path, boundaries))
		}
	}
	return out
}

func writeWindowCoverage(ctx context.Context, q *db.Queries, windowID string, coverage []FolderCoverage) error {
	for _, folder := range coverage {
		boundaries := folder.Boundaries
		if boundaries == nil {
			boundaries = []CoverageBoundary{}
		}
		raw, err := json.Marshal(boundaries)
		if err != nil {
			return err
		}
		if err := q.UpsertSourceCommandWindowCoverage(ctx, db.UpsertSourceCommandWindowCoverageParams{
			WindowID: windowID, RootID: folder.RootID, Path: folder.Path,
			Coverage: string(folder.State), Reason: string(folder.Reason),
			BoundariesJson: string(raw), OmittedBoundaries: int64(folder.OmittedBoundaries),
		}); err != nil {
			return err
		}
	}
	return nil
}

// Coverage and its invalidation commit with the window's final state.
func (s *Commands) finishWindow(ctx context.Context, w *openCommandWindow, admissionMode string, coverage []FolderCoverage, ended time.Time) error {
	var committedSignal *sourcefeed.StagedDelivery
	defer func() { committedSignal.DeliverCommitted() }()
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := q.EndSourceCommandWindow(ctx, db.EndSourceCommandWindowParams{
		AdmissionMode: admissionMode, EndedTs: ended.Format(time.RFC3339Nano), ID: w.id,
	}); err != nil {
		return err
	}
	if err := writeWindowCoverage(ctx, q, w.id, coverage); err != nil {
		return err
	}
	if err := q.DeleteSourceCommandWindowStarts(ctx, w.id); err != nil {
		return err
	}
	w.receiptMu.Lock()
	defer w.receiptMu.Unlock()
	var pruned int64
	if !w.receiptRequested {
		pruned, err = q.DeleteSourceCommandWindowIfUnreferenced(ctx, w.id)
		if err != nil {
			return err
		}
	}
	var signal *sourcefeed.StagedDelivery
	if len(coverage) > 0 {
		if signalRoots := projectSignalRoots(ctx, q, w); len(signalRoots) > 0 {
			signal, err = sourcefeed.EmitProjectSignalTx(ctx, tx, w.projectID, signalRoots)
			if err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.receiptPruned = pruned != 0
	committedSignal = signal
	return nil
}

// projectSignalRoots returns the workspace roots to target for live projection
// invalidation. Outside-only windows have no attached w.roots, so they resolve
// the project's non-outside roots from the ledger DB (falling back to the
// outside root) so project views refresh without attaching overlay roots.
func projectSignalRoots(ctx context.Context, q *db.Queries, w *openCommandWindow) []projectroot.RootRef {
	if len(w.roots) > 0 {
		return rootRefsOf(w.roots)
	}
	if refs, err := attachedRootRefs(ctx, q, w.projectID); err == nil && len(refs) > 0 {
		return refs
	}
	if w.outside != nil && w.outside.rootID != "" {
		return []projectroot.RootRef{projectroot.OutsideRef(w.outside.rootID)}
	}
	return nil
}

// attachedRootRefs reads the project's folders without its outside namespace.
func attachedRootRefs(ctx context.Context, q *db.Queries, projectID string) ([]projectroot.RootRef, error) {
	rows, err := q.ListProjectRoots(ctx, projectID)
	if err != nil {
		return nil, err
	}
	refs := make([]projectroot.RootRef, 0, len(rows))
	for _, row := range rows {
		if row.Kind == "outside" || row.ID == "" {
			continue
		}
		refs = append(refs, projectroot.RootRef{ID: row.ID, Path: row.Path})
	}
	return refs, nil
}

// publishCoverage stores coverage decided apart from the end of the window's row
// and announces it, together with what also writes.
func (s *Commands) publishCoverage(ctx context.Context, w *openCommandWindow, coverage []FolderCoverage, also func(*db.Queries) error) error {
	var committedSignal *sourcefeed.StagedDelivery
	defer func() { committedSignal.DeliverCommitted() }()
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := writeWindowCoverage(ctx, q, w.id, coverage); err != nil {
		return err
	}
	if also != nil {
		if err := also(q); err != nil {
			return err
		}
	}
	var signal *sourcefeed.StagedDelivery
	if roots := projectSignalRoots(ctx, q, w); len(roots) > 0 {
		if signal, err = sourcefeed.EmitProjectSignalTx(ctx, tx, w.projectID, roots); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committedSignal = signal
	return nil
}

// windowCoverage reads the stored coverage of windows, keyed by window id.
func (s *Commands) windowCoverage(ctx context.Context, idsJSON string) (map[string][]FolderCoverage, error) {
	rows, err := s.queries.ListSourceCommandWindowCoverage(ctx, idsJSON)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]FolderCoverage)
	for _, row := range rows {
		folder := FolderCoverage{
			RootID: row.RootID, Path: row.Path,
			State: api.SourceWindowCoverage(row.Coverage), Reason: api.SourceWindowGapReason(row.Reason),
			OmittedBoundaries: int(row.OmittedBoundaries),
		}
		if err := json.Unmarshal([]byte(row.BoundariesJson), &folder.Boundaries); err != nil {
			return nil, err
		}
		out[row.WindowID] = append(out[row.WindowID], folder)
	}
	return out, nil
}

// Coverage lists folders whose comparison has a verdict.
func (o *OpenCommandWindow) Coverage() []FolderCoverage {
	if o == nil || o.window == nil {
		return nil
	}
	w := o.window
	w.mu.Lock()
	out := append([]FolderCoverage(nil), w.coverage...)
	// A missed launch decides the attached roots before settlement does.
	missed := w.noBaseline && w.coverage == nil
	w.mu.Unlock()
	if missed {
		out = w.attachedCoverage(nil)
	}
	out = append(out, w.outside.decided()...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Folder < out[j].Folder })
	return out
}

// NoteMissedLaunch marks coverage incomplete for a process that ran without a window.
func (o *OpenCommandWindow) NoteMissedLaunch() {
	if o == nil || o.window == nil {
		return
	}
	o.window.mu.Lock()
	o.window.noBaseline = true
	o.window.mu.Unlock()
	o.window.outside.noteMissed()
}

// MarkUnconfined replaces outside folders with one host-wide observation gap.
func (o *OpenCommandWindow) MarkUnconfined() {
	if o == nil || o.window == nil {
		return
	}
	o.window.outside.markUnconfined()
}
