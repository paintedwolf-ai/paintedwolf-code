package native

import (
	"context"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Preview describes one change of a program to files on disk, for the review of
// all of them. It changes nothing.
func (d *PythonMutationDoor) Preview(ctx context.Context, change pythondocuments.StagedFileMutation) ([]tools.FileChange, error) {
	root, err := d.rootFor(change.Target)
	if err != nil {
		return nil, err
	}
	target := d.mutationTargetFor(root, change.Target.RelPath)
	switch change.Operation {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite, pythonruntime.WorkspaceDelete, pythonruntime.WorkspaceMove:
		if change.Source != nil {
			source := d.mutationTargetFor(root, change.Source.RelPath)
			same := sameEntry(source.Abs, target.Abs)
			if change.HasModifiedBytes {
				if err := d.checkMovedAway(ctx, source, target, same); err != nil {
					return nil, err
				}
			}
			if same {
				break
			}
		}
		checked, err := checkTaken(ctx, d.tctx, nil, taking{removes: change.Operation == pythonruntime.WorkspaceDelete}, target)
		if err != nil {
			return nil, err
		}
		d.taken.Hold(target.Abs, checked)
	}
	switch change.Operation {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		return d.previewWrite(ctx, target, change.Data)
	case pythonruntime.WorkspaceDelete:
		return d.previewRemoval(ctx, target)
	case pythonruntime.WorkspaceMkdir:
		return []tools.FileChange{d.describe(agentMutation{Op: api.SourceChangeOpCreate, AbsPath: target.Abs, IsDir: true}, target.Location, fseffect.Location{}, false)}, nil
	case pythonruntime.WorkspaceMove:
		if change.Source == nil {
			return nil, pythonruntime.ErrnoENOENT
		}
		source := d.mutationTargetFor(root, change.Source.RelPath)
		if change.HasModifiedBytes {
			write, err := d.previewWrite(ctx, target, change.Data)
			if err != nil {
				return nil, err
			}
			removal, err := d.previewRemoval(ctx, source)
			return append(write, removal...), err
		}
		return d.previewRename(ctx, source, target)
	}
	mutation, err := metadataMutation(ctx, target, timesDescription(change.AccessTime, change.ModifyTime), "")
	if err != nil {
		return nil, err
	}
	return []tools.FileChange{d.describe(mutation, target.Location, fseffect.Location{}, true)}, nil
}

// checkMovedAway checks the file that a move with new content leaves behind: what
// it held goes to no other place. A plain rename takes its content along.
func (d *PythonMutationDoor) checkMovedAway(ctx context.Context, source, target mutationTarget, same bool) error {
	published := source.Abs
	if same {
		published = target.Abs
	}
	checked, err := checkTakenFrom(ctx, d.tctx, nil, taking{removes: !same}, published, source)
	if err != nil {
		return err
	}
	d.taken.Hold(published, checked)
	return nil
}

func (d *PythonMutationDoor) describe(m agentMutation, target, from fseffect.Location, metadata bool) tools.FileChange {
	preview := agentMutationPreview(d.tctx, m, target, from)
	if metadata {
		preview.PreviewNote = m.MetadataChange
	}
	return m.fileChange(preview, metadata)
}

// previewWrite describes data at target.
func (d *PythonMutationDoor) previewWrite(ctx context.Context, target mutationTarget, data []byte) ([]tools.FileChange, error) {
	before, err := captureAgentFileAt(target.Location, ctx, nil, true)
	if err != nil {
		return nil, err
	}
	mutation := agentMutation{Op: api.SourceChangeOpWrite, AbsPath: target.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size,
		After: data, AfterSHA256: textfile.SHA256(data), AfterSize: int64(len(data))}
	if !before.exists {
		mutation.Op = api.SourceChangeOpCreate
	}
	out := []tools.FileChange{d.describe(mutation, target.Location, fseffect.Location{}, false)}
	replaced, needed, err := unversionedReplacement(ctx, d.tctx, target, mutation)
	if err == nil && needed && replaced.Unrecoverable {
		out = append(out, d.describe(replaced, target.Location, fseffect.Location{}, true))
	}
	return out, err
}

func (d *PythonMutationDoor) previewRemoval(ctx context.Context, target mutationTarget) ([]tools.FileChange, error) {
	mutation, _, err := prepareRemoval(ctx, d.tctx, target, nil)
	if err != nil {
		return nil, err
	}
	return []tools.FileChange{d.describe(mutation, target.Location, fseffect.Location{}, mutation.Unrecoverable)}, nil
}

func (d *PythonMutationDoor) previewRename(ctx context.Context, from, to mutationTarget) ([]tools.FileChange, error) {
	after, err := captureAgentFileAt(from.Location, ctx, nil, true)
	if err != nil {
		return nil, err
	}
	displaced, before, err := prepareRemoval(ctx, d.tctx, to, nil)
	if err != nil {
		return nil, err
	}
	mutation := agentMutation{Op: api.SourceChangeOpRename, AbsPath: to.Abs, FromAbsPath: from.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size,
		After: after.content, AfterSHA256: after.sha256, AfterSize: after.size, IsDir: after.isDir}
	out := []tools.FileChange{d.describe(mutation, to.Location, from.Location, false)}
	if after.isDir {
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return nil, err
		}
		memory, err := toolcontract.NewProgramMemory(limits)
		if err != nil {
			return nil, err
		}
		inside, err := ruledFilesIn(ctx, d.tctx, memory, api.SourceChangeOpRename, from.Location, from.Abs, to.Abs)
		if err != nil {
			return nil, err
		}
		out = append(out, inside...)
	}
	if before.exists && before.isDir == after.isDir && displaced.Unrecoverable {
		out = append(out, d.describe(displaced, to.Location, fseffect.Location{}, true))
	}
	return out, nil
}

// sameEntry reports whether two paths name one entry, as on a file system that
// ignores case.
func sameEntry(a, b string) bool {
	first, err := os.Lstat(a)
	if err != nil {
		return false
	}
	second, err := os.Lstat(b)
	return err == nil && os.SameFile(first, second)
}

// RepositoryRemovals finds the repositories that the program removes as a whole.
// review describes them for the question, and inside lists the entries of their
// .git, which are no changes of their own. Any other removal in a .git is refused,
// and in the project any other change.
func (d *PythonMutationDoor) RepositoryRemovals(ctx context.Context, changes []pythondocuments.StagedFileMutation) (review []tools.FileChange, inside map[string]bool, err error) {
	var removed, metadata []string
	targets := map[string]mutationTarget{}
	for _, change := range changes {
		root, err := d.rootFor(change.Target)
		if err != nil {
			return nil, nil, err
		}
		target := d.mutationTargetFor(root, change.Target.RelPath)
		removes := change.Operation == pythonruntime.WorkspaceDelete
		if removes {
			removed = append(removed, target.Abs)
			targets[target.Abs] = target
		}
		if InRepositoryMetadata(change.Target.RelPath) {
			if !removes && root.AdmitPath == nil {
				// The chat's own folders take what a program writes.
				continue
			}
			if !removes {
				return nil, nil, projectpaths.WriteRefusal(d.tctx, target.Abs)
			}
			metadata = append(metadata, target.Abs)
		}
	}
	whole, err := WholeRepositories(ctx, removed)
	if err != nil {
		return nil, nil, err
	}
	inside = map[string]bool{}
	for _, path := range metadata {
		if !slices.ContainsFunc(whole, func(folder string) bool { return confine.PathAtOrUnder(path, folder) }) {
			return nil, nil, projectpaths.WriteRefusal(d.tctx, path)
		}
		inside[path] = true
	}
	for _, folder := range whole {
		stores, err := storesIn(ctx, folder)
		if err != nil {
			return nil, nil, err
		}
		display := folder
		if _, rel, ok := d.tctx.SourceLocation(folder); ok {
			display = rel
		}
		if err := checkStoresUnused(d.tctx, folder, display, stores); err != nil {
			return nil, nil, err
		}
		if len(stores) == 0 || d.tctx.InSessionScratch(folder) {
			continue
		}
		target := targets[folder]
		mutation := agentMutation{Op: api.SourceChangeOpDelete, AbsPath: folder, IsDir: true}
		if err := measureAgentRemoval(ctx, d.tctx, target, &mutation, display); err != nil {
			return nil, nil, err
		}
		mutation.Repositories = repositoriesToAsk(d.tctx, mutation, stores)
		if mutation.Repositories == 0 {
			continue
		}
		if err := addRepositoryNote(ctx, display, &mutation); err != nil {
			return nil, nil, err
		}
		review = append(review, d.describe(mutation, target.Location, fseffect.Location{}, true))
	}
	return review, inside, nil
}
