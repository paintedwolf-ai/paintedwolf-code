package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
		if file.Before.Mode.IsDir() || file.After.Mode.IsDir() {
			preview.PreviewNote = submoduleNote(file.Before.ObjectID, file.After.ObjectID)
		} else if file.Before.ObjectID != "" || file.After.ObjectID != "" {
			preview.PreviewNote = fmt.Sprintf("Index object changes from %s to %s.", file.Before.ObjectID, file.After.ObjectID)
		}
		if file.Before.Exists && file.After.Exists && file.Before.SHA256 == file.After.SHA256 && file.Before.Mode != file.After.Mode {
			preview.PreviewNote = fmt.Sprintf("File mode changes from %s to %s.", file.Before.Mode, file.After.Mode)
		}
		changes = append(changes, tools.FileChange{Path: resolved.Abs, Preview: preview})
	}
	return tc.ReviewFileChanges(ctx, changes...)
}

func submoduleNote(before, after string) string {
	switch {
	case before == "":
		return "The submodule is recorded at commit " + after + "."
	case after == "":
		return "The submodule, recorded at commit " + before + ", is no longer recorded."
	default:
		return "The submodule's recorded commit changes from " + before + " to " + after + "."
	}
}

func resolveGitReviewTarget(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, tool string, file git.RestoreFile) (projectpaths.Resolved, error) {
	blocked := projectpaths.BlockedParent{Replaced: file.Blocker, Allow: file.IndexOnly && !file.After.Exists}
	return resolveGitWriteTarget(ctx, tc, boundary, tool, file.Path, blocked, func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.GitPathDenied, Data: map[string]any{"path": filepath.ToSlash(path), "tool": tool}}
	})
}

func resolveGitWriteTarget(
	ctx context.Context,
	tc tools.ToolContext,
	boundary *sandbox.Boundary,
	tool string,
	relPath string,
	blocked projectpaths.BlockedParent,
	deny func(string) error,
) (projectpaths.Resolved, error) {
	resolved, err := projectpaths.ResolveWriteRootRelative(ctx, boundary, tc, relPath, blocked, func(r projectpaths.Resolved) error {
		return assertResolvedProfileWriteGlobs(ctx, boundary, tc, r, r.ScopeRel, tool)
	})
	if err != nil {
		relSlash := filepath.ToSlash(relPath)
		return projectpaths.Resolved{}, writePathReject(ctx, boundary, tc, relSlash, tc.ProfileID(), tool, err, deny)
	}
	return resolved, nil
}
