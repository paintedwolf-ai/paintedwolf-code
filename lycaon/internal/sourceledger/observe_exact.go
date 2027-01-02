package sourceledger

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/api"
)

// exactPath is one file a Git effect names, as it was before the effect.
type exactPath struct {
	path   string
	before *observedFile
	// followed means the history had a live head, so path observation records
	// how that file changed.
	followed bool
}

func (s *Inventory) readExactPaths(ctx context.Context, projectID string, root RootSpec, paths []string) ([]exactPath, error) {
	exact := make([]exactPath, 0, len(paths))
	for _, path := range paths {
		item := exactPath{path: path}
		var err error
		if item.followed, err = s.followsPath(ctx, projectID, root, path); err != nil {
			return nil, err
		}
		if !item.followed {
			if item.before, err = s.readExactPath(ctx, root, path); err != nil {
				return nil, err
			}
		}
		exact = append(exact, item)
	}
	return exact, nil
}

// recordExactPaths records what path observation leaves out: files without a
// head, and the new entry where a file and a link took each other's place.
func (s *Inventory) recordExactPaths(ctx context.Context, projectID string, root RootSpec, exact []exactPath, cause observationCause) error {
	var removed, written []RecordInput
	operation := newID()
	for _, item := range exact {
		if item.followed {
			still, err := s.followsPath(ctx, projectID, root, item.path)
			if err != nil {
				return err
			}
			if still {
				continue
			}
		}
		before := item.before
		after, err := s.readExactPath(ctx, root, item.path)
		if err != nil {
			return err
		}
		if before != nil && after != nil && before.kind == after.kind && before.sha == after.sha {
			continue
		}
		input := func(op api.SourceChangeOp, before, after *observedFile) RecordInput {
			in := RecordInput{
				RecordLocation: RecordLocation{RootID: root.ID, Path: item.path},
				ProjectID:      projectID, BranchID: root.BranchID, Op: op, OperationID: operation,
			}
			if before != nil {
				in.EntryKind, in.BeforeSHA256, in.Before, in.BeforeSize = before.kind, before.sha, before.bytes, before.size
			}
			if after != nil {
				in.EntryKind, in.AfterSHA256, in.After, in.AfterSize = after.kind, after.sha, after.bytes, after.size
			}
			return cause.apply(in)
		}
		if before != nil && after != nil && before.kind == after.kind {
			written = append(written, input(api.SourceChangeOpWrite, before, after))
			continue
		}
		if before != nil {
			removed = append(removed, input(api.SourceChangeOpDelete, before, nil))
		}
		if after != nil {
			written = append(written, input(api.SourceChangeOpCreate, nil, after))
		}
	}
	// A removed file can make room for the folder of a written one.
	_, err := s.recordObservedBatch(ctx, append(removed, written...))
	return err
}

func (s *Inventory) followsPath(ctx context.Context, projectID string, root RootSpec, path string) (bool, error) {
	head, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: projectID, BranchID: root.BranchID.String(), RootID: root.ID, Path: path,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && !api.SourceVersionState(head.State).IsContentless(), err
}

// readExactPath reads the file or link at path. Nothing exists below a file or
// a linked folder.
func (s *Inventory) readExactPath(ctx context.Context, root RootSpec, path string) (*observedFile, error) {
	rootPath := cleanRootPath(root.Path)
	if blocker, err := fspath.FolderBlocker(rootPath, path); err != nil || blocker != "" {
		return nil, err
	}
	link, err := observedLink(rootPath, path)
	if err != nil || link != nil {
		return link, err
	}
	entry, present, err := s.snapshots.Identify(ctx, rootPath, path)
	if err != nil || !present {
		return nil, err
	}
	file, err := s.observedVersion(ctx, root.ID, entry)
	if err != nil {
		return nil, err
	}
	file.kind = EntryKindFile
	return file, nil
}
