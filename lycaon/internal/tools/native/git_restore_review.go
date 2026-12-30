package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func reviewGitFiles(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, tool string, files []git.RestoreFile) error {
	changes := make([]tools.FileChange, 0, len(files))
	for _, file := range files {
		resolved, err := resolveGitReviewTarget(ctx, tc, boundary, tool, file)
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
		mutation := agentMutation{Op: op, AbsPath: resolved.Abs, Before: file.Before.Bytes, After: file.After.Bytes,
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
		changes = append(changes, tools.FileChange{Path: resolved.Abs, Preview: preview})
	}
	return tc.ReviewFileChanges(ctx, changes...)
}

func resolveGitReviewTarget(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, tool string, file git.RestoreFile) (projectpaths.Resolved, error) {
	resolved, err := assertGitOperationPath(ctx, boundary, tc, gitReviewModelPath(file.Path), tool)
	if err == nil {
		return resolved, nil
	}
	if !file.IndexOnly || file.After.Exists || sandbox.HasParentTraversal(file.Path) {
		return projectpaths.Resolved{}, err
	}
	// A vanished index record below a path that is now a regular file on disk
	// cannot resolve through that file as a directory. Verify the blocking
	// regular-file ancestor through projectpaths so the vanished index record
	// is shown for approval under the same resolved root.
	cleanRel := filepath.ToSlash(filepath.Clean(file.Path))
	for ancestor := filepath.Dir(cleanRel); ancestor != "." && ancestor != "/" && ancestor != ""; ancestor = filepath.Dir(ancestor) {
		ancestorResolved, ancestorErr := assertGitOperationPath(ctx, boundary, tc, gitReviewModelPath(ancestor), tool)
		if ancestorErr != nil {
			continue
		}
		info, lerr := os.Lstat(ancestorResolved.Abs)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			continue
		}
		rel := strings.TrimPrefix(cleanRel, ancestor+"/")
		return projectpaths.ChildResolved(tc, ancestorResolved, filepath.FromSlash(rel)), nil
	}
	return projectpaths.Resolved{}, err
}

func gitReviewModelPath(relPath string) string {
	if strings.HasPrefix(relPath, "@") {
		return "./" + relPath
	}
	return relPath
}
