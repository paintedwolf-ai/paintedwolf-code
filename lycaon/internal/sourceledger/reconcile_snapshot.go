package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

func rootIDsByPath(roots []RootSpec) map[string]string {
	out := make(map[string]string, len(roots))
	for _, root := range roots {
		out[cleanRootPath(root.Path)] = root.ID
	}
	return out
}

func rootPathsByID(rootIDs map[string]string) map[string]string {
	out := make(map[string]string, len(rootIDs))
	for path, id := range rootIDs {
		out[id] = path
	}
	return out
}

// rootRefsOf projects this pass's roots for callers that address a tree.
func rootRefsOf(roots []RootSpec) []projectroot.RootRef {
	refs := make([]projectroot.RootRef, 0, len(roots))
	for _, root := range roots {
		refs = append(refs, projectroot.RootRef{ID: root.ID, Path: root.Path})
	}
	return refs
}

// reconcileOutcome is what one pass found and what it wrote.
type reconcileOutcome struct {
	files    int
	recorded int
}

// The file changed after identification; a later pass can read it.
var errVersionMovedOn = errors.New("source file moved on since the generation identified it")

// Reconcile tracked heads by manifest lookup. An open command window also
// admits untracked changes against its starting inventory.
func (s *Inventory) reconcileSnapshot(
	ctx context.Context,
	projectID string,
	snapshot sourcesnapshot.Snapshot,
	roots []RootSpec,
	transitionByRoot map[string]string,
	cause observationCause,
) (reconcileOutcome, error) {
	window := cause.window
	out := reconcileOutcome{files: snapshot.FileCount}
	initialized, err := s.hasTrackingCheckpoint(ctx, projectID)
	if err != nil {
		return out, err
	}
	if !initialized {
		return out, s.seedTrackingBoundary(ctx, projectID)
	}
	rootIDs := rootIDsByPath(roots)
	out.recorded, err = s.observeMoves(ctx, projectID, roots, s.placesIn(snapshot, rootIDs), transitionByRoot, nil)
	if err != nil {
		return out, err
	}
	heads, err := s.observedRootHeads(ctx, projectID, roots)
	if err != nil {
		return out, err
	}
	// One pass is one observation batch.
	cause.batchID = newID()
	rootPaths := rootPathsByID(rootIDs)
	live := make(map[string]struct{}, len(heads))
	var unread []sourcesnapshot.Boundary
	for _, head := range heads {
		if api.SourceVersionState(head.State).IsContentless() {
			continue
		}
		live[entryKey(head.RootID, head.Path)] = struct{}{}
		rootPath, known := rootPaths[head.RootID]
		if !known {
			continue
		}
		cause.gitTransitionID = transitionByRoot[head.RootID]
		recorded, err := s.reconcileHead(ctx, projectID, snapshot, rootPath, head, cause)
		out.recorded += recorded
		var hidden *fspath.UnreadError
		if errors.As(err, &hidden) {
			// The head stands until the file can be compared again.
			unread = append(unread, sourcesnapshot.UnreadBoundary(rootPath, head.Path, hidden.Cause))
			continue
		}
		if err != nil {
			return out, err
		}
	}
	if window == nil {
		recorded, err := s.admitUnclaimed(ctx, projectID, cause, roots, snapshot, live, rootIDs, transitionByRoot)
		out.recorded += recorded
		return out, err
	}
	start, _, err := window.startSnapshot(ctx, s.snapshots)
	if err != nil {
		return out, err
	}
	window.mu.Lock()
	window.admissionMode = string(snapshot.AdmissionMode)
	window.attachedBoundaries = mergeBoundaries(start.Unobserved(), snapshot.Unobserved(), unread)
	window.mu.Unlock()
	admitted, err := s.windowAdmissions(ctx, projectID, cause, window, snapshot, live, rootIDs, transitionByRoot)
	if err != nil {
		return out, err
	}
	recorded, err := s.recordWindowAdmissions(ctx, admitted)
	out.recorded += recorded
	if err == nil {
		window.noteRecorded(admitted)
	}
	return out, err
}

// reconcileHead records how one tracked path differs from its head. A path that
// could not be read returns an UnreadError and records nothing.
func (s *Inventory) reconcileHead(
	ctx context.Context, projectID string, snapshot sourcesnapshot.Snapshot,
	rootPath string, head db.SourceBranchHeads, cause observationCause,
) (int, error) {
	if api.SourceVersionState(head.State) == api.SourceVersionStateLink {
		return s.reconcileLinkHead(ctx, projectID, rootPath, head, cause)
	}
	entry, found, err := s.snapshots.Lookup(ctx, snapshot.ID, rootPath, head.Path)
	if err != nil {
		return 0, err
	}
	if found {
		if same, err := s.headHoldsEntry(ctx, head, entry); err != nil || same {
			return 0, err
		}
	}
	// The manifest can predate a write recorded during its capture, so
	// omission or disagreement is confirmed against the live file, read
	// after the head it is compared with.
	entry, found, err = s.snapshots.Identify(ctx, rootPath, head.Path)
	if err != nil {
		return 0, err
	}
	var observed *observedFile
	if found {
		if same, err := s.headHoldsEntry(ctx, head, entry); err != nil || same {
			return 0, err
		}
		observed, err = s.observedVersion(ctx, head.RootID, entry)
		if errors.Is(err, errVersionMovedOn) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
	}
	landed, err := s.recordObservation(ctx, projectID, head, observed, newID(), cause)
	if err != nil || !landed {
		return 0, err
	}
	return 1, nil
}

func (s *Inventory) reconcileLinkHead(ctx context.Context, projectID, rootPath string, head db.SourceBranchHeads, cause observationCause) (int, error) {
	observed, err := observedLink(rootPath, head.Path)
	if err != nil || (observed != nil && observed.sha == head.ContentSha256) {
		return 0, err
	}
	landed, err := s.recordObservation(ctx, projectID, head, observed, newID(), cause)
	if err != nil || !landed {
		return 0, err
	}
	if observed != nil {
		return 1, nil
	}
	// A regular file may have replaced the link. The old link identity
	// must close before the new file receives its own identity.
	entry, found, err := s.snapshots.Identify(ctx, rootPath, head.Path)
	if err != nil || !found {
		return 1, err
	}
	file, err := s.observedVersion(ctx, head.RootID, entry)
	if errors.Is(err, errVersionMovedOn) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	created := cause.apply(RecordInput{
		RecordLocation: RecordLocation{RootID: head.RootID, Path: head.Path, EntryKind: EntryKindFile},
		ProjectID:      projectID, BranchID: sourcebranch.ID(head.BranchID), Op: api.SourceChangeOpCreate,
		AfterSHA256: file.sha, After: file.bytes, AfterSize: file.size, OperationID: newID(),
	})
	recorded, err := s.recordObservedBatch(ctx, []RecordInput{created})
	return 1 + recorded, err
}

func observedLink(rootPath, rel string) (*observedFile, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, &fspath.UnreadError{Path: filepath.Join(rootPath, rel), Cause: err}
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(rel)
	if fspath.Gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, &fspath.UnreadError{Path: filepath.Join(rootPath, rel), Cause: err}
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil, nil
	}
	text, err := root.Readlink(rel)
	if fspath.Gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, &fspath.UnreadError{Path: filepath.Join(rootPath, rel), Cause: err}
	}
	raw, sha, size := LinkContent(text)
	return &observedFile{path: rel, kind: EntryKindLink, sha: sha, bytes: raw, size: size}, nil
}

// LinkContent records the link text itself, including its exact spelling.
func LinkContent(text string) (body []byte, digest string, size int64) {
	body = []byte(text)
	return body, sourceblob.ContentSHA(body), int64(len(body))
}

// Compare raw digests, then retained object IDs, then file bytes.
func (s *Inventory) headHoldsEntry(ctx context.Context, head db.SourceBranchHeads, entry sourcesnapshot.Entry) (bool, error) {
	if api.SourceVersionState(head.State) != api.SourceVersionStateContent || head.ContentSha256 == "" {
		return false, nil
	}
	if entry.SHA256 != "" {
		return entry.SHA256 == head.ContentSha256, nil
	}
	if entry.GitOID != "" {
		object, err := s.queries.GetSourceBlobObject(ctx, head.ContentSha256)
		if err == nil {
			return object.GitOidSha1 == entry.GitOID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	digest, err := s.snapshots.Digest(ctx, entry)
	if errors.Is(err, sourcesnapshot.ErrContentUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return digest == head.ContentSha256, nil
}

// observedVersion is what a pass learned about one admitted file: its
// digest and, when small enough and still held somewhere, its bytes.
func (s *Inventory) observedVersion(ctx context.Context, rootID string, entry sourcesnapshot.Entry) (*observedFile, error) {
	sha, raw, err := s.versionFacts(ctx, entry)
	if err != nil {
		return nil, err
	}
	if sha == "" {
		return nil, errVersionMovedOn
	}
	return &observedFile{rootID: rootID, path: entry.Path, sha: sha, bytes: raw, size: entry.Size}, nil
}

// Resolve the digest and bounded content from available snapshot bytes.
func (s *Inventory) versionFacts(ctx context.Context, entry sourcesnapshot.Entry) (string, []byte, error) {
	sha := entry.SHA256
	var raw []byte
	if entry.Size <= sourceblob.MaxRevisionContentBytes {
		bytes, err := s.snapshots.Bytes(ctx, entry)
		switch {
		case err == nil:
			raw = bytes
			if sha == "" {
				sha = sourceblob.ContentSHA(raw)
			}
		case !errors.Is(err, sourcesnapshot.ErrContentUnavailable):
			return "", nil, err
		}
	}
	if sha == "" {
		digest, err := s.snapshots.Digest(ctx, entry)
		switch {
		case err == nil:
			sha = digest
		case !errors.Is(err, sourcesnapshot.ErrContentUnavailable):
			return "", nil, err
		}
	}
	return sha, raw, nil
}

// admitUnclaimed records what registered windows saw but none may claim, as
// outside changes: untracked drift has no head for a pass to find, so without
// this it would never reach history. Moving each start past it keeps a window
// that claims again later from taking it; a start stays while this pass could
// not observe what it holds.
func (s *Inventory) admitUnclaimed(
	ctx context.Context,
	projectID string,
	cause observationCause,
	roots []RootSpec,
	snapshot sourcesnapshot.Snapshot,
	live map[string]struct{},
	rootIDs map[string]string,
	transitionByRoot map[string]string,
) (int, error) {
	windows := s.commands.unclaimedWindows(projectID, roots)
	var inputs []RecordInput
	seen := make(map[string]struct{})
	starts := make(map[string]struct{})
	for _, window := range windows {
		start := window.currentStart()
		if _, repeat := starts[start]; repeat || start == snapshot.ID {
			continue
		}
		starts[start] = struct{}{}
		admitted, err := s.windowAdmissions(ctx, projectID, cause, window, snapshot, live, rootIDs, transitionByRoot)
		if err != nil {
			return 0, err
		}
		for _, in := range admitted {
			key := entryKey(in.RootID, in.Path)
			if _, repeat := seen[key]; !repeat {
				seen[key] = struct{}{}
				inputs = append(inputs, in)
			}
		}
	}
	recorded, err := s.recordWindowAdmissions(ctx, inputs)
	if err != nil {
		return recorded, err
	}
	for _, window := range windows {
		window.noteRecorded(inputs)
		start, held, err := window.startSnapshot(ctx, s.snapshots)
		if err != nil {
			return recorded, err
		}
		if !held || !sourcesnapshot.Compare(start, snapshot).Hides() {
			window.moveStart(snapshot.ID)
		}
	}
	return recorded, nil
}

// Admit untracked changes against the source window's start, reading only changed
// manifest buckets, and record them with cause.
func (s *Inventory) windowAdmissions(
	ctx context.Context,
	projectID string,
	cause observationCause,
	window *openCommandWindow,
	snapshot sourcesnapshot.Snapshot,
	live map[string]struct{},
	rootIDs map[string]string,
	transitionByRoot map[string]string,
) ([]RecordInput, error) {
	start, ok, err := window.startSnapshot(ctx, s.snapshots)
	if err != nil || !ok {
		return nil, err
	}
	comparison := sourcesnapshot.Compare(start, snapshot)
	var inputs []RecordInput
	now := time.Now().UTC()
	err = s.snapshots.Diff(ctx, start.ID, snapshot.ID, func(change sourcesnapshot.Change) error {
		if !comparison.Observed(change) {
			return nil
		}
		rootID, known := rootIDs[change.RootPath()]
		if !known {
			return nil
		}
		key := entryKey(rootID, change.Path())
		if _, tracked := live[key]; tracked || change.After == nil && window.hasRecordedGone(key) {
			return nil
		}
		cause.gitTransitionID = transitionByRoot[rootID]
		in, err := s.admissionInput(ctx, cause.apply(RecordInput{
			RecordLocation: RecordLocation{RootID: rootID, Path: change.Path(), EntryKind: EntryKindFile},
			ProjectID:      projectID, BranchID: branchForObservedRoot(window.roots, rootID), TS: now}), change.Before, change.After)
		if err != nil {
			return err
		}
		inputs = append(inputs, in)
		return nil
	})
	return inputs, err
}

// admissionInput completes an admitted file's record from the snapshot entries
// before and after it changed: a missing before is a creation, a missing after
// a deletion. A before whose bytes were not retained keeps only its digest.
func (s *Inventory) admissionInput(ctx context.Context, in RecordInput, before, after *sourcesnapshot.Entry) (RecordInput, error) {
	switch {
	case before == nil:
		in.Op = api.SourceChangeOpCreate
	case after == nil:
		in.Op = api.SourceChangeOpDelete
	default:
		in.Op = api.SourceChangeOpWrite
	}
	if before != nil {
		sha, raw, err := s.versionFacts(ctx, *before)
		if err != nil {
			return in, err
		}
		in.BeforeSHA256, in.BeforeSize, in.Before = sha, before.Size, raw
	}
	if after != nil {
		sha, raw, err := s.versionFacts(ctx, *after)
		if err != nil {
			return in, err
		}
		in.AfterSHA256, in.AfterSize, in.After = sha, after.Size, raw
	}
	return in, nil
}

// seedTrackingBoundary records when sparse tracking begins.
func (s *Inventory) seedTrackingBoundary(ctx context.Context, projectID string) error {
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	if initialized, err := s.hasTrackingCheckpoint(ctx, projectID); err != nil || initialized {
		return err
	}
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	ordinal, err := q.LatestSourceOrdinal(ctx, projectID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	parentID := ""
	if parent, parentErr := q.LatestStructuralSourceCheckpoint(ctx, projectID); parentErr == nil {
		parentID = parent.ID
	} else if !errors.Is(parentErr, sql.ErrNoRows) {
		return parentErr
	}
	if err := q.InsertSourceCheckpoint(ctx, db.InsertSourceCheckpointParams{
		ID: newID(), ProjectID: projectID, Kind: CheckpointTracking,
		Label: "Tracking started", ParentID: parentID,
		CreatedOrdinal: ordinal, CreatedTs: now,
	}); err != nil {
		return err
	}
	return tx.Commit()
}
