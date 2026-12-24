package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// leftEntry is an open document whose file is no longer at its path.
type leftEntry struct {
	db.EditorDocumentEntry
	head db.SourceBranchHeads
}

// placesFunc offers the places an observation has seen that may hold the entry.
type placesFunc func(context.Context, leftEntry, func(PathRef) (bool, error)) error

// observeMoves records where the files of open documents went. A path alone
// cannot tell a move from a deletion and an unrelated new file; the file system
// entry can, so nothing else decides it.
func (s *Inventory) observeMoves(ctx context.Context, projectID string, roots []RootSpec, places placesFunc, transitionByRoot map[string]string, actor *Contributor) (int, error) {
	left, err := s.leftEntries(ctx, projectID, roots)
	if err != nil || len(left) == 0 {
		return 0, err
	}
	var failures []error
	var drifts []pathDrift
	for _, entry := range left {
		drift, err := s.movedEntry(ctx, roots, entry, places)
		if err != nil {
			failures = append(failures, fmt.Errorf("follow %s: %w", entry.Path, err))
		}
		if drift != nil {
			drifts = append(drifts, *drift)
		}
	}
	landed, err := s.recordPathDrift(ctx, projectID, roots, drifts, transitionByRoot, actor)
	if err != nil {
		return 0, errors.Join(append(failures, err)...)
	}
	if err := sourcefeed.EmitBatch(ctx, observedMoves(projectID, roots, landed)); err != nil {
		failures = append(failures, fmt.Errorf("signal: %w", err))
	}
	return len(landed), errors.Join(failures...)
}

// leftEntries returns the open documents whose entry has gone, and notes the
// entry of each document that still has one.
func (s *Inventory) leftEntries(ctx context.Context, projectID string, roots []RootSpec) ([]leftEntry, error) {
	documents, err := db.EditorDocumentEntries(ctx, s.sqlDB, projectID)
	if err != nil {
		return nil, err
	}
	var left []leftEntry
	for _, document := range documents {
		root, known := observedRoot(roots, document.RootID)
		if !known || root.BranchID.String() != document.BranchID {
			continue
		}
		identity, err := fspath.EntryIdentity(absolutePath(root, document.Path))
		if err == nil {
			document.EntryIdentity = identity
			if err := db.SetEditorDocumentEntry(ctx, s.sqlDB, document); err != nil {
				return nil, err
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) || document.EntryIdentity == "" {
			continue
		}
		head, err := s.documentHead(ctx, projectID, document)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		left = append(left, leftEntry{EditorDocumentEntry: document, head: head})
	}
	return left, nil
}

// documentHead prefers the file recorded at the document's path: a recreated
// file has a new identity there.
func (s *Inventory) documentHead(ctx context.Context, projectID string, d db.EditorDocumentEntry) (db.SourceBranchHeads, error) {
	head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{ProjectID: projectID, BranchID: d.BranchID, RootID: d.RootID, Path: d.Path})
	if errors.Is(err, sql.ErrNoRows) {
		return s.queries.GetSourceBranchHeadByFile(ctx, db.GetSourceBranchHeadByFileParams{ProjectID: projectID, BranchID: d.BranchID, FileID: d.FileID})
	}
	return head, err
}

// movedInput turns the record of a file that left into the record of its move.
// A file already recorded as gone reappears at the new place, and another
// branch gets its own record of the arrival.
func movedInput(in RecordInput, to MovedTo) RecordInput {
	if to.BranchID != in.BranchID {
		in.Op, in.MovedTo = api.SourceChangeOpDelete, &to
		in.AfterSHA256, in.After, in.AfterSize = "", nil, 0
		return in
	}
	if in.Op != api.SourceChangeOpCreate {
		in.Op, in.FromRootID, in.FromPath = api.SourceChangeOpRename, in.RootID, in.Path
	}
	in.RootID, in.Path = to.RootID, to.Path
	return in
}

func (s *Inventory) movedEntry(ctx context.Context, roots []RootSpec, entry leftEntry, places placesFunc) (*pathDrift, error) {
	var drift *pathDrift
	var unread error
	err := places(ctx, entry, func(place PathRef) (bool, error) {
		root, known := observedRoot(roots, place.RootID)
		if !known {
			return false, nil
		}
		identity, err := fspath.EntryIdentity(absolutePath(root, place.Path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			unread = errors.Join(unread, err)
		}
		if err != nil || identity != entry.EntryIdentity {
			return false, nil //nolint:nilerr // Another place may still hold the entry.
		}
		file, present, err := s.snapshots.Identify(ctx, cleanRootPath(root.Path), place.Path)
		if err != nil || !present {
			return false, err
		}
		observed, err := s.observedVersion(ctx, place.RootID, file)
		if errors.Is(err, errVersionMovedOn) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		drift = &pathDrift{head: entry.head, observed: observed, rootID: entry.RootID,
			movedTo: &MovedTo{BranchID: root.BranchID, RootID: root.ID, Path: place.Path}}
		return true, nil
	})
	if drift == nil {
		err = errors.Join(err, unread)
	}
	return drift, err
}

// placesAmong looks at the observed paths themselves. An observed folder may
// be the entry's own folder or any folder above it, under a new name.
func placesAmong(refs []PathRef) placesFunc {
	return func(_ context.Context, entry leftEntry, holds func(PathRef) (bool, error)) error {
		for _, ref := range refs {
			for below := ""; ; {
				if found, err := holds(PathRef{RootID: ref.RootID, Path: path.Join(ref.Path, below)}); found || err != nil {
					return err
				}
				rest := strings.TrimSuffix(strings.TrimSuffix(entry.Path, below), "/")
				if rest == "" {
					break
				}
				below = path.Join(path.Base(rest), below)
			}
		}
		return nil
	}
}

// placesIn looks at every file of a complete snapshot. A moved file keeps its
// name or its size; one that lost both is a different file to its reader too.
func (s *Inventory) placesIn(snapshot sourcesnapshot.Snapshot, rootIDs map[string]string) placesFunc {
	return func(ctx context.Context, entry leftEntry, holds func(PathRef) (bool, error)) error {
		size, err := s.recordedSize(ctx, entry.head)
		if err != nil {
			return err
		}
		stop := errors.New("entry found")
		err = s.snapshots.ForEachEntry(ctx, snapshot.ID, func(file sourcesnapshot.Entry) error {
			rootID, known := rootIDs[file.RootPath]
			if !known || file.Size != size && path.Base(file.Path) != path.Base(entry.Path) {
				return nil
			}
			found, err := holds(PathRef{RootID: rootID, Path: file.Path})
			if found && err == nil {
				return stop
			}
			return err
		})
		if errors.Is(err, stop) {
			return nil
		}
		return err
	}
}

func (s *Inventory) recordedSize(ctx context.Context, head db.SourceBranchHeads) (int64, error) {
	if head.VersionID == "" || api.SourceVersionState(head.State).IsContentless() {
		return -1, nil
	}
	version, err := s.queries.GetSourceVersion(ctx, head.VersionID)
	return version.ByteSize, err
}

func observedMoves(projectID string, roots []RootSpec, drifts []pathDrift) []sourcefeed.Change {
	changes := make([]sourcefeed.Change, 0, len(drifts))
	isDir := false
	for _, drift := range drifts {
		changes = append(changes, sourcefeed.Change{
			ProjectID: projectID, WorkspaceID: sourceworkspace.ID(projectID, rootRefsOf(roots)), WorkspaceKind: api.SourceWorkspaceKindProject,
			RootID: drift.movedTo.RootID, Path: drift.movedTo.Path, FromRootID: drift.head.RootID, FromPath: drift.head.Path,
			Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginExternal, IsDir: &isDir, AfterSHA256: drift.observed.sha,
		})
	}
	return changes
}

func observedRoot(roots []RootSpec, id string) (RootSpec, bool) {
	for _, root := range roots {
		if root.ID == id {
			return root, true
		}
	}
	return RootSpec{BranchID: sourcebranch.Trunk}, false
}

func absolutePath(root RootSpec, rel string) string {
	return filepath.Join(cleanRootPath(root.Path), filepath.FromSlash(rel))
}
