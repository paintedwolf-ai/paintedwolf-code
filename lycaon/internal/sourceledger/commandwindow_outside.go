package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// OutsideRootSpec identifies a command write root and any excluded subtrees.
type OutsideRootSpec struct {
	// Path is the folder's (or exact file's) canonical host path.
	Path string
	// Omit holds subtrees covered elsewhere or excluded from source history.
	Omit []string
	// ExactFile observes only Path itself without snapshotting its parent folder.
	ExactFile bool
	// Explicit marks a target declared for this invocation (eligible for outside
	// recording under sourcescope.OutsideRecordingPolicy); implicit roots remain
	// non-explicit through settlement.
	Explicit bool
	// Gap, when set, records the folder as not observed for that reason
	// without reading it.
	Gap api.SourceWindowGapReason
}

type outsideSnapshotPort interface {
	Ensure(context.Context, sourcesnapshot.Request) (sourcesnapshot.Snapshot, error)
	OutsideScope(root string, omit []string) *sourcescope.Scope
}

type outsideFolder struct {
	spec        OutsideRootSpec
	rel         string
	start       sourcesnapshot.Snapshot
	identity    os.FileInfo
	anchorPath  string
	anchorInfo  os.FileInfo
	absentStart bool
	exactReady  bool
	exactStart  outsideExactState
	verdict     *FolderCoverage
}

// outsideObservation compares write roots beyond the project without binding watchers.
type outsideObservation struct {
	// rootID is the project's outside namespace; empty means none is observed.
	rootID string
	joins  chan struct{}

	mu         sync.Mutex
	folders    []*outsideFolder
	rawPaths   []string
	unconfined bool
	missed     bool
}

func (o *outsideObservation) markUnconfined() {
	o.mu.Lock()
	o.unconfined = true
	o.mu.Unlock()
}

func (o *outsideObservation) noteMissed() {
	o.mu.Lock()
	o.missed = true
	o.mu.Unlock()
}

// An unconfined launch replaces all outside coverage with one host-wide gap.
func (o *outsideObservation) decided() []FolderCoverage {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rootID == "" {
		return nil
	}
	if o.unconfined {
		return []FolderCoverage{notObserved(o.rootID, "", projectroot.OutsidePath, api.SourceWindowGapUnconfined)}
	}
	var out []FolderCoverage
	for _, folder := range o.folders {
		switch {
		case o.missed:
			out = append(out, notObserved(o.rootID, folder.rel, folder.spec.Path, api.SourceWindowGapBaselineIncomplete))
		case folder.verdict != nil:
			out = append(out, *folder.verdict)
		}
	}
	return out
}

// New parent folders omit previously joined subtrees to preserve their baselines.
func (o *outsideObservation) join(specs []OutsideRootSpec) []*outsideFolder {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, spec := range specs {
		if cleaned := cleanRootPath(spec.Path); cleaned != "" {
			o.rawPaths = append(o.rawPaths, cleaned)
		}
	}
	if o.rootID == "" {
		return nil
	}
	var added []*outsideFolder
	for _, spec := range specs {
		spec.Path = cleanRootPath(spec.Path)
		rel, ok := projectroot.OutsideRel(spec.Path)
		if !ok || o.covers(spec.Path) {
			continue
		}
		for _, folder := range o.folders {
			if confine.PathAtOrUnder(folder.spec.Path, spec.Path) {
				spec.Omit = append(spec.Omit, folder.spec.Path)
			}
		}
		folder := &outsideFolder{spec: spec, rel: rel}
		o.folders = append(o.folders, folder)
		if spec.Gap != "" {
			verdict := notObserved(o.rootID, rel, spec.Path, spec.Gap)
			folder.verdict = &verdict
			continue
		}
		added = append(added, folder)
	}
	return added
}

// covers reports whether path lies in a folder already joined without being
// omitted. A gap or exact-file entry covers only itself, so a narrower grant
// or sibling is still observed. Caller holds mu.
func (o *outsideObservation) covers(path string) bool {
	for _, folder := range o.folders {
		if folder.spec.Gap != "" || folder.spec.ExactFile {
			if confine.PathEqual(path, folder.spec.Path) {
				return true
			}
			continue
		}
		if !confine.PathAtOrUnder(path, folder.spec.Path) {
			continue
		}
		if !isOmittedPath(path, folder.spec.Omit) {
			return true
		}
	}
	return false
}

func isOmittedPath(path string, omits []string) bool {
	for _, omit := range omits {
		if omit != "" && confine.PathAtOrUnder(path, omit) {
			return true
		}
	}
	return false
}

func (o *outsideObservation) settle(folder *outsideFolder, verdict FolderCoverage) {
	o.mu.Lock()
	folder.verdict = &verdict
	o.mu.Unlock()
}

func (o *outsideObservation) pending() []*outsideFolder {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.unconfined || o.missed {
		return nil
	}
	var out []*outsideFolder
	for _, folder := range o.folders {
		if folder.verdict == nil && (folder.start.ID != "" || folder.absentStart || folder.exactReady) {
			out = append(out, folder)
		}
	}
	return out
}

func (s *Commands) outsideNamespace(ctx context.Context, projectID string) (string, error) {
	id, err := s.queries.GetProjectOutsideRootID(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Commands) snapshotOutside(ctx context.Context, spec OutsideRootSpec, identity os.FileInfo) (sourcesnapshot.Snapshot, error) {
	before, err := outsideFolderIdentity(spec.Path, identity)
	if err != nil {
		return sourcesnapshot.Snapshot{}, &sourcesnapshot.TreeError{Path: spec.Path, Cause: err}
	}
	snapshot, err := s.outsideSnapshots.Ensure(ctx, sourcesnapshot.Request{
		Roots:     []sourcesnapshot.Root{{Path: spec.Path}},
		Scope:     s.outsideSnapshots.OutsideScope(spec.Path, spec.Omit),
		Unwatched: true,
	})
	if err != nil {
		return snapshot, err
	}
	if _, err := outsideFolderIdentity(spec.Path, before); err != nil {
		return snapshot, &sourcesnapshot.TreeError{Path: spec.Path, Cause: err}
	}
	return snapshot, nil
}

// A replacement folder does not inherit the original observation.
func outsideFolderIdentity(folder string, want os.FileInfo) (os.FileInfo, error) {
	info, err := os.Lstat(folder)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || fspath.CanonicalPath(folder) != folder || (want != nil && !os.SameFile(want, info)) {
		return nil, &os.PathError{Op: "observe", Path: folder, Err: os.ErrInvalid}
	}
	return info, nil
}

// nearestExistingAncestor walks upward from path's parent to anchor an absent
// target against ancestor directory replacement or symlink swapping before
// settlement.
func nearestExistingAncestor(path string) (string, os.FileInfo, error) {
	cur := filepath.Dir(path)
	for {
		info, err := outsideFolderIdentity(cur, nil)
		if err == nil {
			return cur, info, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil, os.ErrNotExist
		}
		cur = parent
	}
}

// liveOutsideSpec re-evaluates the active recording policy and merges live
// omissions into spec.Omit so newly protected roots or descendants are never
// snapshotted.
func liveOutsideSpec(spec OutsideRootSpec, sessionScratch string) (OutsideRootSpec, bool) {
	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: sessionScratch})
	if !policy.Decide(spec.Path).Allowed {
		return OutsideRootSpec{}, false
	}
	live := spec
	if omissions := policy.OmissionsFor(spec.Path); len(omissions) > 0 {
		merged := make([]string, 0, len(spec.Omit)+len(omissions))
		merged = append(merged, spec.Omit...)
		for _, omit := range omissions {
			if !isOmittedPath(omit, merged) {
				merged = append(merged, omit)
			}
		}
		live.Omit = merged
	}
	return live, true
}

// baselineOutside records how folders beyond the project looked. A folder that cannot be read leaves a coverage gap; a failure of the
// host's stores is a *StartNotRecordedError.
func (s *Commands) baselineOutside(ctx context.Context, w *openCommandWindow, specs []OutsideRootSpec) ([]string, error) {
	added := w.outside.join(specs)
	if len(added) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, windowSettlePassBudget)
	defer cancel()
	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: w.sessionScratch})
	var starts []string
	var failures []error
	for _, folder := range added {
		liveSpec, allowed := liveOutsideSpec(folder.spec, w.sessionScratch)
		if !allowed {
			w.outside.settle(folder, notObserved(w.outside.rootID, folder.rel, folder.spec.Path, api.SourceWindowGapBaselineIncomplete))
			continue
		}
		if folder.spec.ExactFile {
			state, err := captureExactFileState(ctx, folder.spec.Path, nil, policy)
			if err != nil {
				slog.InfoContext(ctx, "command window outside exact baseline", "window_id", w.id, "path", folder.spec.Path, "err", err)
				w.outside.settle(folder, notObserved(w.outside.rootID, folder.rel, folder.spec.Path,
					gapReason(err, api.SourceWindowGapBaselineIncomplete, api.SourceWindowGapIoError)))
				continue
			}
			w.outside.mu.Lock()
			folder.exactStart, folder.exactReady = state, true
			w.outside.mu.Unlock()
			continue
		}
		identity, err := outsideFolderIdentity(folder.spec.Path, nil)
		if errors.Is(err, os.ErrNotExist) {
			if fspath.CanonicalPath(folder.spec.Path) != folder.spec.Path {
				w.outside.settle(folder, notObserved(w.outside.rootID, folder.rel, folder.spec.Path, api.SourceWindowGapIoError))
				continue
			}
			anchorPath, anchorInfo, anchorErr := nearestExistingAncestor(folder.spec.Path)
			if anchorErr != nil {
				w.outside.settle(folder, notObserved(w.outside.rootID, folder.rel, folder.spec.Path, api.SourceWindowGapIoError))
				continue
			}
			w.outside.mu.Lock()
			folder.absentStart, folder.anchorPath, folder.anchorInfo = true, anchorPath, anchorInfo
			w.outside.mu.Unlock()
			continue
		}
		var snapshot sourcesnapshot.Snapshot
		if err == nil {
			snapshot, err = s.snapshotOutside(ctx, liveSpec, identity)
			var unrecorded *StartNotRecordedError
			if errors.As(startFailure(ctx, err), &unrecorded) {
				failures = append(failures, unrecorded)
			}
		}
		if err != nil {
			slog.InfoContext(ctx, "command window outside baseline", "window_id", w.id, "folder", folder.spec.Path, "err", err)
			w.outside.settle(folder, notObserved(w.outside.rootID, folder.rel, folder.spec.Path,
				gapReason(err, api.SourceWindowGapBaselineIncomplete, api.SourceWindowGapIoError)))
			continue
		}
		w.outside.mu.Lock()
		folder.start, folder.identity = snapshot, identity
		w.outside.mu.Unlock()
		starts = append(starts, snapshot.ID)
	}
	return starts, errors.Join(failures...)
}

// AddOutsideRoots captures how new write roots looked before a launch.
func (o *OpenCommandWindow) AddOutsideRoots(ctx context.Context, specs []OutsideRootSpec) error {
	if o == nil || o.store == nil || len(specs) == 0 {
		return nil
	}
	if o.window.outside.rootID == "" {
		o.window.outside.join(specs)
		return nil
	}
	// Concurrent launches wait until a joining root has a baseline and its before-images.
	joins := o.window.outside.joins
	select {
	case joins <- struct{}{}:
		defer func() { <-joins }()
	case <-ctx.Done():
		return ctx.Err()
	}
	starts, err := o.store.baselineOutside(ctx, o.window, specs)
	if err != nil {
		return err
	}
	if len(starts) == 0 {
		return nil
	}
	return startFailure(ctx, o.store.retention.Retain(ctx, o.window, starts...))
}

// Each folder settles independently so a failure leaves other observations intact.
func (s *Commands) settleOutside(ctx context.Context, w *openCommandWindow) {
	resolver := linkedCheckoutResolver(w.roots)
	if w.outside.rootID == "" {
		w.outside.invalidateAllLinked(resolver)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, windowSettlePassBudget)
	defer cancel()
	w.outside.mu.Lock()
	wholeGap := w.outside.unconfined || w.outside.missed
	w.outside.mu.Unlock()
	if wholeGap {
		w.outside.invalidateAllLinked(resolver)
	}
	for _, folder := range w.outside.pending() {
		w.outside.settle(folder, s.compareOutside(ctx, w, folder, resolver))
	}
	coverage := w.outside.decided()
	if len(coverage) == 0 {
		return
	}
	publish := context.WithoutCancel(ctx)
	if err := s.storeWindowCoverage(publish, w.id, coverage); err != nil {
		slog.WarnContext(ctx, "command window outside coverage", "window_id", w.id, "err", err)
		return
	}
	if signalRoots := projectSignalRoots(publish, s.queries, w); len(signalRoots) > 0 {
		if err := sourcefeed.EmitProjectSignal(publish, w.projectID, signalRoots); err != nil {
			slog.WarnContext(ctx, "command window outside publication", "window_id", w.id, "err", err)
		}
	}
}

func (s *Commands) compareOutside(ctx context.Context, w *openCommandWindow, folder *outsideFolder, resolver *gitrepo.CheckoutResolver) FolderCoverage {
	if folder.spec.ExactFile {
		return s.compareExactOutside(ctx, w, folder, resolver)
	}
	if folder.absentStart {
		return s.compareAbsentOutside(ctx, w, folder, resolver)
	}
	gap := func(err error, otherwise api.SourceWindowGapReason) FolderCoverage {
		invalidateLinkedFolder(resolver, folder.spec.Path)
		slog.InfoContext(ctx, "command window outside settlement", "window_id", w.id, "folder", folder.spec.Path, "err", err)
		return notObserved(w.outside.rootID, folder.rel, folder.spec.Path, gapReason(err, api.SourceWindowGapTimeBudget, otherwise))
	}
	if err := ctx.Err(); err != nil {
		return gap(err, api.SourceWindowGapCanceled)
	}
	liveSpec, allowed := liveOutsideSpec(folder.spec, w.sessionScratch)
	if !allowed {
		return gap(os.ErrPermission, api.SourceWindowGapIoError)
	}
	end, err := s.snapshotOutside(ctx, liveSpec, folder.identity)
	if err != nil {
		return gap(err, api.SourceWindowGapIoError)
	}
	comparison := outsideComparison{
		start: folder.start, end: end,
		beforeGaps: boundaryPaths(folder.start.Boundaries), afterGaps: boundaryPaths(end.Boundaries),
	}
	changedAbs, err := s.inventory.recordOutsideChanges(ctx, w, w.outside.rootID, liveSpec, comparison)
	if err != nil {
		return gap(err, api.SourceWindowGapSettlementFailed)
	}
	invalidateLinkedChanges(resolver, folder.spec.Path, changedAbs, comparison.boundaries())
	return observedCoverage(w.outside.rootID, folder.rel, folder.spec.Path, comparison.boundaries())
}

// Tracked files reconcile from their ledger head. New identities record both snapshot states.
func (s *Inventory) recordOutsideChanges(ctx context.Context, w *openCommandWindow, rootID string, spec OutsideRootSpec, comparison outsideComparison) ([]string, error) {
	cause := observationCause{batchID: newID(), window: w}
	now := time.Now().UTC()
	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: w.sessionScratch})
	var admitted []RecordInput
	var changedAbs []string
	err := s.snapshots.Diff(ctx, comparison.start.ID, comparison.end.ID, func(change sourcesnapshot.Change) error {
		absPath := filepath.Join(change.RootPath(), filepath.FromSlash(change.Path()))
		if isOmittedPath(absPath, spec.Omit) || !policy.Decide(absPath).Allowed {
			return nil
		}
		changedAbs = append(changedAbs, absPath)
		if !comparison.observed(change) {
			return nil
		}
		rel, ok := projectroot.OutsideRel(absPath)
		if !ok {
			return nil
		}
		head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
			ProjectID: w.projectID, BranchID: sourcebranch.Trunk.String(), RootID: rootID, Path: rel,
		})
		if errors.Is(err, sql.ErrNoRows) {
			in, err := s.admissionInput(ctx, cause.apply(RecordInput{
				RecordLocation: RecordLocation{RootID: rootID, Path: rel, EntryKind: EntryKindFile},
				ProjectID:      w.projectID, BranchID: sourcebranch.Trunk, TS: now,
			}), change.Before, change.After)
			if err != nil {
				return err
			}
			admitted = append(admitted, in)
			return nil
		}
		if err != nil {
			return err
		}
		return s.recordOutsideHead(ctx, w.projectID, head, change, cause)
	})
	if err != nil {
		return nil, err
	}
	_, err = s.recordWindowAdmissions(ctx, admitted)
	return changedAbs, err
}

// The command's baseline can be newer than the last retained head.
func (s *Inventory) recordOutsideHead(ctx context.Context, projectID string, head db.SourceBranchHeads, change sourcesnapshot.Change, cause observationCause) error {
	if api.SourceVersionState(head.State) == api.SourceVersionStateDirectory {
		return nil
	}
	if change.After == nil {
		if api.SourceVersionState(head.State) == api.SourceVersionStateAbsent {
			return nil
		}
	} else {
		same, err := s.headHoldsEntry(ctx, head, *change.After)
		if err != nil || same {
			return err
		}
	}
	input := cause.apply(RecordInput{
		RecordLocation: RecordLocation{RootID: head.RootID, Path: head.Path, EntryKind: EntryKindFile},
		ProjectID:      projectID, BranchID: sourcebranch.ID(head.BranchID), FileID: head.FileID, OperationID: newID(),
	})
	input, err := s.admissionInput(ctx, input, change.Before, change.After)
	if err != nil || (change.After != nil && input.AfterSHA256 == "") {
		return err
	}
	recording, err := s.writer.prepare(ctx, []RecordInput{input})
	if err != nil {
		return err
	}
	_, err = s.commitObservation(ctx, &preparedObservation{projectID: projectID, head: head, recording: recording})
	return err
}
