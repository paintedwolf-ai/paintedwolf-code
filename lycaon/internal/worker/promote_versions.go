package worker

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// resultVersions reads files as a result was given them and as the result left
// them: from its checkpoint, or from its workspace and the baseline of that.
func (s *MergeService) resultVersions(ctx context.Context, work promoteWork) versionsOf {
	open := sync.OnceValues(func() (versionsOf, error) { return s.checkpointVersions(ctx, work) })
	return func(path string, needBase bool) (base, left checkpoint.FileVersion, err error) {
		stored, err := open()
		if err != nil {
			return base, left, err
		}
		if stored == nil {
			return workspaceVersions(ctx, work, path, needBase)
		}
		return stored(path, needBase)
	}
}

// checkpointVersions reads from the result's checkpoint, or is nil when it has none.
func (s *MergeService) checkpointVersions(ctx context.Context, work promoteWork) (versionsOf, error) {
	store, manifest, promoter, stored, err := session.NewTaskCheckpointPromoter(work.task, work.roots, work.checkpointID)
	if err != nil || !stored {
		return nil, err
	}
	preview, manifest, err := taskCheckpointPlan(ctx, s, work.task, work.roots, manifest, promoter, nil)
	if err != nil {
		return nil, err
	}
	type kept struct {
		base  layeredfs.BaseCapture
		final string
	}
	files := make(map[string]kept, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		files[session.QualifyCheckpointPath(entry.Path, work.roots)] = kept{entry.Base, entry.Final.SHA256}
	}
	// A conflict names the version it compared with, also for a file under a new spelling.
	for _, conflict := range preview.Conflicts {
		files[session.QualifyCheckpointPath(conflict.Path, work.roots)] = kept{conflict.Base, conflict.WorkerFinal.SHA256}
	}
	return func(path string, needBase bool) (base, left checkpoint.FileVersion, err error) {
		file, changed := files[path]
		if !changed {
			return base, left, errors.New("the result does not change it")
		}
		return storedVersions(store, file.base, file.final, needBase)
	}, nil
}

// storedVersions reads what a checkpoint keeps of a file. A deleted one has no digest.
func storedVersions(store *checkpoint.Store, from layeredfs.BaseCapture, final string, needBase bool) (base, left checkpoint.FileVersion, err error) {
	if needBase {
		switch {
		case from.Kind == layeredfs.EntryAbsent:
		case from.Kind == layeredfs.EntryRegular && from.SHA256 != "":
			if base.Body, err = store.ReadBlob(from.SHA256); err != nil {
				return base, left, err
			}
			base.Exists = true
		default:
			return base, left, errors.New("the version it started from is not known")
		}
	}
	if final == "" {
		return base, left, nil
	}
	left.Body, err = store.ReadBlob(final)
	left.Exists = err == nil
	return base, left, err
}

func workspaceVersions(ctx context.Context, work promoteWork, path string, needBase bool) (base, left checkpoint.FileVersion, err error) {
	promote := PromoteRootsForTask(work.task, work.roots)
	identity, err := promote.locateIdentity(work.task, path)
	if err != nil {
		return base, left, err
	}
	if needBase {
		baseline, err := workspacebaseline.Open(ctx, work.task.WorkspaceBaselinePath, workspacebaseline.ContentStore(work.task.WorkspaceBaselinePath))
		if err != nil {
			return base, left, err
		}
		defer func() { _ = baseline.Close() }()
		if base, err = baselineVersion(ctx, baseline, projectroot.BaselineDisplayPath(promote.Roots, identity.RootID, identity.ScopeRel)); err != nil {
			return base, left, err
		}
	}
	left.Body, left.Exists, err = readWorkerFile(identity.Branch)
	return base, left, err
}
