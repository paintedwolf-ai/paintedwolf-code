package sourceledger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxExactFileReadBytes caps bounded hashing of a single exact-file target so
// concurrent growth or giant files fail closed with a coverage gap instead of
// unbounded reads.
const maxExactFileReadBytes = 64 << 20

var errExactFileTooLarge = errors.New("exact file exceeds observation size bound")

type outsideExactState struct {
	exists     bool
	parentInfo os.FileInfo
	anchorPath string
	anchorInfo os.FileInfo
	sha256     string
	size       int64
	raw        []byte
}

// boundedContentWriter retains up to limit bytes and discards further writes
// while marking overflow so concurrent file growth never buffers unboundedly.
type boundedContentWriter struct {
	limit    int64
	buf      bytes.Buffer
	overflow bool
}

func (w *boundedContentWriter) Write(p []byte) (int, error) {
	if w.overflow {
		return len(p), nil
	}
	if int64(w.buf.Len())+int64(len(p)) > w.limit {
		w.overflow = true
		w.buf.Reset()
		return len(p), nil
	}
	_, _ = w.buf.Write(p)
	return len(p), nil
}

// captureExactFileState inspects one explicit file target without snapshotting
// its parent directory. It respects ctx cancellation, bounds reads and retained
// content, and refuses protected paths, symlinks, non-regular files, symlinked
// ancestors, and parent/ancestor directory replacements.
func captureExactFileState(ctx context.Context, path string, want *outsideExactState, policy sourcescope.OutsideRecordingPolicy) (outsideExactState, error) {
	if err := ctx.Err(); err != nil {
		return outsideExactState{}, err
	}
	if !policy.Decide(path).Allowed {
		return outsideExactState{}, &os.PathError{Op: "observe", Path: path, Err: os.ErrPermission}
	}
	if fspath.CanonicalPath(path) != path {
		return outsideExactState{}, &os.PathError{Op: "observe", Path: path, Err: os.ErrInvalid}
	}
	if want != nil && want.anchorPath != "" {
		if _, err := outsideFolderIdentity(want.anchorPath, want.anchorInfo); err != nil {
			return outsideExactState{}, err
		}
	}
	parentDir := filepath.Dir(path)
	var wantParent os.FileInfo
	if want != nil {
		wantParent = want.parentInfo
	}
	var parentInfo os.FileInfo
	var anchorPath string
	var anchorInfo os.FileInfo
	if info, err := outsideFolderIdentity(parentDir, wantParent); err == nil {
		parentInfo = info
		anchorPath, anchorInfo = parentDir, info
	} else if errors.Is(err, os.ErrNotExist) && wantParent == nil {
		var anchorErr error
		anchorPath, anchorInfo, anchorErr = nearestExistingAncestor(path)
		if anchorErr != nil {
			return outsideExactState{}, anchorErr
		}
	} else {
		return outsideExactState{}, err
	}

	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return outsideExactState{exists: false, parentInfo: parentInfo, anchorPath: anchorPath, anchorInfo: anchorInfo}, nil
	}
	if err != nil {
		return outsideExactState{}, err
	}
	if !info.Mode().IsRegular() {
		return outsideExactState{}, &os.PathError{Op: "observe", Path: path, Err: os.ErrInvalid}
	}
	f, err := os.Open(path)
	if err != nil {
		return outsideExactState{}, err
	}
	defer func() { _ = f.Close() }()
	openedInfo, err := f.Stat()
	if err != nil {
		return outsideExactState{}, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return outsideExactState{}, &os.PathError{Op: "observe", Path: path, Err: os.ErrInvalid}
	}
	h := sha256.New()
	retained := &boundedContentWriter{limit: sourceblob.MaxRevisionContentBytes}
	if openedInfo.Size() > sourceblob.MaxRevisionContentBytes {
		retained.overflow = true
	}
	src := io.LimitReader(contextio.Reader{Context: ctx, Source: f}, maxExactFileReadBytes+1)
	n, err := io.Copy(io.MultiWriter(h, retained), src)
	if err != nil {
		return outsideExactState{}, err
	}
	if n > maxExactFileReadBytes {
		return outsideExactState{}, errExactFileTooLarge
	}
	if parentInfo != nil {
		if _, err := outsideFolderIdentity(parentDir, parentInfo); err != nil {
			return outsideExactState{}, err
		}
	}
	if want != nil && want.anchorPath != "" {
		if _, err := outsideFolderIdentity(want.anchorPath, want.anchorInfo); err != nil {
			return outsideExactState{}, err
		}
	}
	var raw []byte
	if !retained.overflow {
		raw = retained.buf.Bytes()
	}
	return outsideExactState{
		exists:     true,
		parentInfo: parentInfo,
		anchorPath: anchorPath,
		anchorInfo: anchorInfo,
		sha256:     hex.EncodeToString(h.Sum(nil)),
		size:       n,
		raw:        raw,
	}, nil
}

func (s *Commands) compareExactOutside(ctx context.Context, w *openCommandWindow, folder *outsideFolder, resolver *gitrepo.CheckoutResolver) FolderCoverage {
	gap := func(err error, otherwise api.SourceWindowGapReason) FolderCoverage {
		invalidateLinkedFolder(resolver, folder.spec.Path)
		slog.InfoContext(ctx, "command window outside exact settlement", "window_id", w.id, "path", folder.spec.Path, "err", err)
		return notObserved(w.outside.rootID, folder.rel, folder.spec.Path, gapReason(err, api.SourceWindowGapTimeBudget, otherwise))
	}
	if err := ctx.Err(); err != nil {
		return gap(err, api.SourceWindowGapCanceled)
	}
	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: w.sessionScratch})
	after, err := captureExactFileState(ctx, folder.spec.Path, &folder.exactStart, policy)
	if err != nil {
		return gap(err, api.SourceWindowGapIoError)
	}
	before := folder.exactStart
	if (!before.exists && !after.exists) || (before.exists && after.exists && before.sha256 == after.sha256 && before.size == after.size) {
		return observedCoverage(w.outside.rootID, folder.rel, folder.spec.Path, nil)
	}
	if err := s.inventory.recordExactOutsideChange(ctx, w, w.outside.rootID, folder.spec.Path, before, after, policy); err != nil {
		return gap(err, api.SourceWindowGapSettlementFailed)
	}
	invalidateLinkedChanges(resolver, filepath.Dir(folder.spec.Path), []string{folder.spec.Path}, nil)
	return observedCoverage(w.outside.rootID, folder.rel, folder.spec.Path, nil)
}

func (s *Inventory) recordExactOutsideChange(ctx context.Context, w *openCommandWindow, rootID, absPath string, before, after outsideExactState, policy sourcescope.OutsideRecordingPolicy) error {
	if !policy.Decide(absPath).Allowed {
		return nil
	}
	rel, ok := projectroot.OutsideRel(absPath)
	if !ok {
		return nil
	}
	cause := observationCause{batchID: newID(), window: w}
	now := time.Now().UTC()
	in := cause.apply(RecordInput{
		RecordLocation: RecordLocation{RootID: rootID, Path: rel, EntryKind: EntryKindFile},
		ProjectID:      w.projectID,
		BranchID:       sourcebranch.Trunk,
		TS:             now,
	})
	switch {
	case !before.exists && after.exists:
		in.Op = api.SourceChangeOpCreate
	case before.exists && !after.exists:
		in.Op = api.SourceChangeOpDelete
	default:
		in.Op = api.SourceChangeOpWrite
	}
	if before.exists {
		in.BeforeSHA256, in.BeforeSize, in.Before = before.sha256, before.size, before.raw
	}
	if after.exists {
		in.AfterSHA256, in.AfterSize, in.After = after.sha256, after.size, after.raw
	}
	head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: w.projectID, BranchID: sourcebranch.Trunk.String(), RootID: rootID, Path: rel,
	})
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.recordWindowAdmissions(ctx, []RecordInput{in})
		return err
	}
	if err != nil {
		return err
	}
	state := api.SourceVersionState(head.State)
	if state == api.SourceVersionStateDirectory {
		return nil
	}
	if !after.exists && state == api.SourceVersionStateAbsent {
		return nil
	}
	if after.exists && state == api.SourceVersionStateContent && head.ContentSha256 == after.sha256 {
		return nil
	}
	in.FileID = head.FileID
	in.OperationID = newID()
	recording, err := s.writer.prepare(ctx, []RecordInput{in})
	if err != nil {
		return err
	}
	_, err = s.commitObservation(ctx, &preparedObservation{projectID: w.projectID, head: head, recording: recording})
	return err
}

func (s *Commands) compareAbsentOutside(ctx context.Context, w *openCommandWindow, folder *outsideFolder, resolver *gitrepo.CheckoutResolver) FolderCoverage {
	gap := func(err error, otherwise api.SourceWindowGapReason) FolderCoverage {
		invalidateLinkedFolder(resolver, folder.spec.Path)
		slog.InfoContext(ctx, "command window outside absent settlement", "window_id", w.id, "folder", folder.spec.Path, "err", err)
		return notObserved(w.outside.rootID, folder.rel, folder.spec.Path, gapReason(err, api.SourceWindowGapTimeBudget, otherwise))
	}
	if err := ctx.Err(); err != nil {
		return gap(err, api.SourceWindowGapCanceled)
	}
	liveSpec, allowed := liveOutsideSpec(folder.spec, w.sessionScratch)
	if !allowed {
		return gap(os.ErrPermission, api.SourceWindowGapIoError)
	}
	if folder.anchorPath != "" {
		if _, err := outsideFolderIdentity(folder.anchorPath, folder.anchorInfo); err != nil {
			return gap(err, api.SourceWindowGapIoError)
		}
	}
	if _, err := os.Lstat(liveSpec.Path); errors.Is(err, os.ErrNotExist) {
		return observedCoverage(w.outside.rootID, folder.rel, liveSpec.Path, nil)
	} else if err != nil {
		return gap(err, api.SourceWindowGapIoError)
	}
	identity, err := outsideFolderIdentity(liveSpec.Path, nil)
	if err != nil {
		return gap(err, api.SourceWindowGapIoError)
	}
	end, err := s.snapshotOutside(ctx, liveSpec, identity)
	if err != nil {
		return gap(err, api.SourceWindowGapIoError)
	}
	changedAbs, err := s.inventory.recordOutsideCreatedTree(ctx, w, w.outside.rootID, liveSpec, end)
	if err != nil {
		return gap(err, api.SourceWindowGapSettlementFailed)
	}
	comparison := outsideComparison{end: end, afterGaps: boundaryPaths(end.Boundaries)}
	invalidateLinkedChanges(resolver, liveSpec.Path, changedAbs, comparison.boundaries())
	return observedCoverage(w.outside.rootID, folder.rel, liveSpec.Path, comparison.boundaries())
}

func (s *Inventory) recordOutsideCreatedTree(ctx context.Context, w *openCommandWindow, rootID string, spec OutsideRootSpec, end sourcesnapshot.Snapshot) ([]string, error) {
	cause := observationCause{batchID: newID(), window: w}
	now := time.Now().UTC()
	policy := sourcescope.NewOutsideRecordingPolicy(sourcescope.OutsideRecordingInputs{SessionScratch: w.sessionScratch})
	var admitted []RecordInput
	var changedAbs []string
	err := s.snapshots.ForEachEntry(ctx, end.ID, func(entry sourcesnapshot.Entry) error {
		absPath := filepath.Join(entry.RootPath, filepath.FromSlash(entry.Path))
		if isOmittedPath(absPath, spec.Omit) || !policy.Decide(absPath).Allowed {
			return nil
		}
		changedAbs = append(changedAbs, absPath)
		rel, ok := projectroot.OutsideRel(absPath)
		if !ok {
			return nil
		}
		entryCopy := entry
		change := sourcesnapshot.Change{Before: nil, After: &entryCopy}
		head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
			ProjectID: w.projectID, BranchID: sourcebranch.Trunk.String(), RootID: rootID, Path: rel,
		})
		if errors.Is(err, sql.ErrNoRows) {
			in, err := s.admissionInput(ctx, cause.apply(RecordInput{
				RecordLocation: RecordLocation{RootID: rootID, Path: rel, EntryKind: EntryKindFile},
				ProjectID:      w.projectID, BranchID: sourcebranch.Trunk, TS: now,
			}), nil, &entryCopy)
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
