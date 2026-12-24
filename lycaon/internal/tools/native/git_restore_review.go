package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func reviewGitFiles(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, tool string, files []git.RestoreFile) error {
	lost, err := onlyCopiesLost(ctx, tc, files)
	if err != nil {
		return err
	}
	changes := make([]tools.FileChange, 0, len(files))
	for _, file := range files {
		absolute := filepath.Join(tools.HostWriteRoot(tc), file.Path)
		if err := assertGitOperationPath(ctx, boundary, tc, absolute, tool); err != nil {
			return err
		}
		resolved, err := projectpaths.ResolveWrite(ctx, boundary, tc, absolute)
		if err != nil {
			return err
		}
		op := api.SourceChangeOpWrite
		if !file.Before.Exists {
			op = api.SourceChangeOpCreate
		}
		if !file.After.Exists {
			op = api.SourceChangeOpDelete
		}
		mutation := agentMutation{Unrecoverable: lost[file.Path] && !file.IndexOnly, Op: op, AbsPath: resolved.Abs, Before: file.Before.Bytes, After: file.After.Bytes,
			BeforeSize: file.Before.Size, AfterSize: file.After.Size, BeforeSHA256: file.Before.SHA256, AfterSHA256: file.After.SHA256}
		preview := agentMutationPreview(tc, mutation, resolved.EffectLocation(), fseffect.Location{})
		switch {
		case file.After.Mode&os.ModeSymlink != 0:
			preview.Operation = "restore symbolic link"
		case file.Before.Mode&os.ModeSymlink != 0 && file.After.Exists:
			preview.Operation = "replace symbolic link with file"
		case file.Before.Mode&os.ModeSymlink != 0:
			preview.Operation = "delete symbolic link"
		}
		if file.IndexOnly {
			preview.Target = tools.FileChangeTargetIndex
			if file.IndexStage > 0 {
				preview.PreviewNote = fmt.Sprintf("Conflict stage %d changes.", file.IndexStage)
			}
		}
		if file.Before.ObjectID != "" || file.After.ObjectID != "" {
			preview.PreviewNote = fmt.Sprintf("Index object changes from %s to %s.", file.Before.ObjectID, file.After.ObjectID)
		}
		if file.Before.Exists && file.After.Exists && file.Before.SHA256 == file.After.SHA256 && file.Before.Mode != file.After.Mode {
			preview.PreviewNote = fmt.Sprintf("File mode changes from %s to %s.", file.Before.Mode, file.After.Mode)
		}
		if mutation.Unrecoverable && op == api.SourceChangeOpDelete {
			size := file.Before.Size
			mutation.RemovalSnapshot = &sourceeffect.RemovalSnapshot{Bytes: size, Files: 1, RecoverySizeKnown: true, RecoveryBytes: size}
			if preview.PreviewNote, err = permanentRemovalNote(ctx, file.Path, &mutation); err != nil {
				return err
			}
		}
		changes = append(changes, tools.FileChange{Path: absolute, Preview: preview, RecoveryLoss: mutation.Unrecoverable})
	}
	return tc.ReviewFileChanges(ctx, changes...)
}

// onlyCopiesLost finds the files whose text neither Git nor source history has
// once the change lands. Losing one needs the consent any such removal does.
func onlyCopiesLost(ctx context.Context, tc tools.ToolContext, files []git.RestoreFile) (map[string]bool, error) {
	if !slices.ContainsFunc(files, git.RestoreFile.LosesText) {
		return nil, nil
	}
	keeps, err := tools.GitTextKeeper(ctx, tc)
	if err != nil {
		return nil, err
	}
	lost := map[string]bool{}
	for _, file := range files {
		if file.LosesText() && !keeps(file.Path, file.Before.Size) {
			lost[file.Path] = true
		}
	}
	return lost, nil
}
