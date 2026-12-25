package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// leftEntry is an open document whose file is no longer at its path.
type leftEntry struct {
	db.EditorDocumentEntry
	head db.SourceBranchHeads
}

// placesFunc offers the places an observation has seen that may hold one of the
// entries, until visit reports that none is left to find.
type placesFunc func(ctx context.Context, left []leftEntry, visit func(PathRef) (done bool, err error)) error

// observeMoves records where the files of open documents went. A path alone
// cannot tell a move from a deletion and an unrelated new file; the file system
// entry can, so nothing else decides it.
func (s *Inventory) observeMoves(ctx context.Context, projectID string, roots []RootSpec, places placesFunc, transitionByRoot map[string]string, actor *Contributor) (int, error) {
	left, err := s.leftEntries(ctx, projectID, roots)
	if err != nil || len(left) == 0 {
		return 0, err
	}
	drifts, failure := s.movedEntries(ctx, roots, left, places)
	landed, err := s.recordPathDrift(ctx, projectID, roots, drifts, transitionByRoot, actor)
	return landed, errors.Join(failure, err)
}

// leftEntries returns the open documents whose file has left its path, and notes
// the entry of each document that still has one. Another entry at the path is
// the same file saved anew, unless it is the file of another open document:
// then files changed places, and this one may be elsewhere too.
func (s *Inventory) leftEntries(ctx context.Context, projectID string, roots []RootSpec) ([]leftEntry, error) {
	documents, err := db.EditorDocumentEntries(ctx, s.sqlDB, projectID)
	if err != nil {
		return nil, err
	}
	var away, replaced []db.EditorDocumentEntry
	found := map[string]string{}
	known := map[string]bool{}
	for _, document := range documents {
		root, observed := observedRoot(roots, document.RootID)
		if !observed || root.BranchID.String() != document.BranchID {
			continue
		}
		identity, err := fspath.EntryIdentity(absolutePath(root, document.Path))
		switch {
		case err == nil && identity == document.EntryIdentity:
			continue
		case err == nil:
			found[document.ID] = identity
			replaced = append(replaced, document)
		case document.EntryIdentity == "" || !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			continue
		default:
			away = append(away, document)
		}
		known[document.EntryIdentity] = document.EntryIdentity != ""
	}
	for _, document := range replaced {
		if document.EntryIdentity != "" && known[found[document.ID]] {
			away = append(away, document)
			continue
		}
		document.EntryIdentity = found[document.ID]
		if err := db.SetEditorDocumentEntry(ctx, s.sqlDB, document); err != nil {
			return nil, err
		}
	}
	var left []leftEntry
	for _, document := range away {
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

// movedEntries finds the entries that left among the offered places. Each place
// is looked at once, however many documents are open.
func (s *Inventory) movedEntries(ctx context.Context, roots []RootSpec, left []leftEntry, places placesFunc) ([]pathDrift, error) {
	missing := make(map[string][]leftEntry, len(left))
	for _, entry := range left {
		missing[entry.EntryIdentity] = append(missing[entry.EntryIdentity], entry)
	}
	var drifts []pathDrift
	var failures, unread []error
	seen := map[PathRef]bool{}
	err := places(ctx, left, func(place PathRef) (bool, error) {
		root, known := observedRoot(roots, place.RootID)
		if !known || seen[place] {
			return false, nil
		}
		seen[place] = true
		identity, err := fspath.EntryIdentity(absolutePath(root, place.Path))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				unread = append(unread, err)
			}
			return false, nil
		}
		entries := missing[identity]
		if len(entries) == 0 {
			return false, nil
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
			failures = append(failures, fmt.Errorf("follow to %s: %w", place.Path, err))
			return false, nil
		}
		delete(missing, identity)
		for _, entry := range entries {
			to := MovedTo{BranchID: root.BranchID, RootID: root.ID, Path: place.Path}
			if !recordedAt(entry.head, to) {
				drifts = append(drifts, pathDrift{head: entry.head, observed: observed, rootID: entry.RootID, movedTo: &to})
			}
		}
		return len(missing) == 0, nil
	})
	if len(missing) > 0 {
		failures = append(failures, unread...)
	}
	for _, entry := range left {
		if len(missing[entry.EntryIdentity]) == 0 {
			continue
		}
		drift, savedErr := s.savedAnew(ctx, roots, entry, left)
		if savedErr != nil {
			failures = append(failures, fmt.Errorf("follow the save of %s: %w", entry.Path, savedErr))
		} else if drift != nil {
			drifts = append(drifts, *drift)
		}
	}
	return drifts, errors.Join(append(failures, err)...)
}

// savedAnew returns a file that was set aside for a save to its place. Some
// programs save by renaming the file, writing a new one in its place and
// dropping the old one. Seen in one look that is one saved file. Seen halfway,
// the record already has the file under the name it was set aside at, and here
// that one is gone while its former place has a file.
func (s *Inventory) savedAnew(ctx context.Context, roots []RootSpec, entry leftEntry, left []leftEntry) (*pathDrift, error) {
	if api.SourceVersionState(entry.head.State) == api.SourceVersionStateAbsent || entry.head.RootID != entry.RootID || entry.head.Path != entry.Path {
		return nil, nil
	}
	origin, moved, err := db.OutsideMoveOrigin(ctx, s.sqlDB, entry.head)
	if err != nil || !moved {
		return nil, err
	}
	root, observed := observedRoot(roots, origin.RootID)
	if !observed || root.BranchID.String() != origin.BranchID {
		return nil, nil
	}
	identity, err := fspath.EntryIdentity(absolutePath(root, origin.Path))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	// The file of another open document came there by itself.
	if err != nil || slices.ContainsFunc(left, func(other leftEntry) bool { return other.EntryIdentity == identity }) {
		return nil, err
	}
	file, present, err := s.snapshots.Identify(ctx, cleanRootPath(root.Path), origin.Path)
	if err != nil || !present {
		return nil, err
	}
	saved, err := s.observedVersion(ctx, origin.RootID, file)
	if errors.Is(err, errVersionMovedOn) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pathDrift{head: entry.head, observed: saved, rootID: entry.RootID, movedTo: &MovedTo{BranchID: root.BranchID, RootID: root.ID, Path: origin.Path}}, nil
}

func recordedAt(head db.SourceBranchHeads, place MovedTo) bool {
	return api.SourceVersionState(head.State) != api.SourceVersionStateAbsent &&
		head.BranchID == place.BranchID.String() && head.RootID == place.RootID && head.Path == place.Path
}

// placesAmong looks at the observed paths themselves. An observed folder may
// be the entry's own folder or any folder above it, under a new name.
func placesAmong(refs []PathRef) placesFunc {
	return func(_ context.Context, left []leftEntry, visit func(PathRef) (bool, error)) error {
		for _, entry := range left {
			for _, ref := range refs {
				for below := ""; ; {
					if done, err := visit(PathRef{RootID: ref.RootID, Path: path.Join(ref.Path, below)}); done || err != nil {
						return err
					}
					rest := strings.TrimSuffix(strings.TrimSuffix(entry.Path, below), "/")
					if rest == "" {
						break
					}
					below = path.Join(path.Base(rest), below)
				}
			}
		}
		return nil
	}
}

// placesIn looks through a complete snapshot once for all entries. A moved file
// keeps its name or its size; one that lost both is a different file to its
// reader too.
func (s *Inventory) placesIn(snapshot sourcesnapshot.Snapshot, rootIDs map[string]string) placesFunc {
	return func(ctx context.Context, left []leftEntry, visit func(PathRef) (bool, error)) error {
		sizes, names := map[int64]bool{}, map[string]bool{}
		for _, entry := range left {
			size, err := s.recordedSize(ctx, entry.head)
			if err != nil {
				return err
			}
			sizes[size], names[path.Base(entry.Path)] = true, true
		}
		stop := errors.New("entries found")
		err := s.snapshots.ForEachEntry(ctx, snapshot.ID, func(file sourcesnapshot.Entry) error {
			rootID, known := rootIDs[file.RootPath]
			if !known || !sizes[file.Size] && !names[path.Base(file.Path)] {
				return nil
			}
			done, err := visit(PathRef{RootID: rootID, Path: file.Path})
			if done && err == nil {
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

// recordedSize is the size of the file's last recorded content. The file may
// already be recorded as gone from where it was.
func (s *Inventory) recordedSize(ctx context.Context, head db.SourceBranchHeads) (int64, error) {
	for id := head.VersionID; id != ""; {
		version, err := s.queries.GetSourceVersion(ctx, id)
		if err != nil {
			return 0, err
		}
		if !api.SourceVersionState(version.State).IsContentless() {
			return version.ByteSize, nil
		}
		id = version.ParentVersionID
	}
	return -1, nil
}

// observedMoves announces the recorded files that are at another place.
func observedMoves(drifts []pathDrift) []sourcefeed.Change {
	changes := make([]sourcefeed.Change, 0, len(drifts))
	isDir := false
	for _, drift := range drifts {
		if drift.movedTo == nil {
			continue
		}
		changes = append(changes, sourcefeed.Change{
			BranchID: sourcebranch.ID(drift.head.BranchID),
			RootID:   drift.movedTo.RootID, Path: drift.movedTo.Path, FromRootID: drift.head.RootID, FromPath: drift.head.Path,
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
