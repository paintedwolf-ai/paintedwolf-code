package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// gitReview reviews the files that one Git change writes and keeps where each
// of them is.
type gitReview struct {
	tc       tools.ToolContext
	boundary *sandbox.Boundary
	tool     string
	paths    map[string]string
	// root is the folder that the paths of a change start from.
	root string
	// keeps is set when Git itself keeps the content that it takes away.
	keeps bool
	// taken holds the unread changes that Git may still discard, by path.
	taken map[string][]sourceview.UnseenChange
}

// settle keeps the files reserved that Git changed, and reports the unread
// changes that went with them.
func (r *gitReview) settle(ctx context.Context, result git.OperationResult) {
	var gone []sourceview.UnseenChange
	for _, file := range result.Changed {
		keepWorkerReservation(r.tc, r.paths[file.Path])
		gone = append(gone, r.taken[file.Path]...)
	}
	sourceview.ReportReplaced(ctx, r.tc, gone...)
}

// checkDiscarded stops a change that would discard an unread change. Content
// that a commit or a stash holds is not lost.
func (r *gitReview) checkDiscarded(ctx context.Context, files []git.RestoreFile) error {
	if r.keeps || r.tc.Source.History.Reads == nil {
		return nil
	}
	files = slices.DeleteFunc(slices.Clone(files), func(file git.RestoreFile) bool {
		return file.IndexOnly || !file.Before.Exists || !file.Before.Mode.IsRegular()
	})
	if len(files) == 0 {
		return nil
	}
	uncommitted, err := git.UncommittedPaths(ctx, r.root)
	if err != nil {
		return err
	}
	var discarded []sourceview.Replaced
	paths := map[string]string{}
	for _, file := range files {
		if !uncommitted[file.Path] {
			continue
		}
		resolved, err := resolveGitReviewTarget(ctx, r.tc, r.boundary, r.tool, file)
		if err != nil {
			return err
		}
		held, release, err := takenFiles(ctx, r.tc, nil, taking{removes: !file.After.Exists, savesDrafts: true}, resolvedMutationTarget(resolved))
		defer release()
		if err != nil {
			return err
		}
		discarded, paths[resolved.Abs] = append(discarded, held...), file.Path
	}
	allowed, err := sourceview.CheckReplaced(ctx, r.tc, discarded...)
	r.taken = map[string][]sourceview.UnseenChange{}
	for _, change := range allowed {
		path := paths[change.Path()]
		r.taken[path] = append(r.taken[path], change)
	}
	return err
}

// approved is ctx for the change that the gate let pass.
func (r *gitReview) approved(ctx context.Context, reads, writes []string) (context.Context, error) {
	if r.tc.Files.FileChangeReview == nil {
		return ctx, nil
	}
	return gitexec.Approved(ctx, reads, writes)
}

func (r *gitReview) review(ctx context.Context, files []git.RestoreFile) error {
	tc, boundary, tool := r.tc, r.boundary, r.tool
	if r.paths == nil {
		r.paths = make(map[string]string, len(files))
	}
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
		r.paths[file.Path] = resolved.Abs
		changes = append(changes, tools.FileChange{Path: resolved.Abs, Preview: preview, Removes: op == api.SourceChangeOpDelete})
	}
	if err := r.checkDiscarded(ctx, files); err != nil {
		return err
	}
	if err := tc.AskAboutFolder(ctx, changes...); err != nil {
		return err
	}
	return tc.ReviewFileChanges(ctx, changes...)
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
	resolved, err := resolveGitEntry(ctx, boundary, tc, relPath, blocked, func(r projectpaths.Resolved) error {
		return assertResolvedProfileWriteGlobs(ctx, boundary, tc, r, r.ScopeRel, tool)
	})
	if err != nil {
		relSlash := filepath.ToSlash(relPath)
		return projectpaths.Resolved{}, writePathReject(ctx, boundary, tc, relSlash, tc.ProfileID(), tool, err, deny)
	}
	return resolved, nil
}

// resolveGitEntry resolves a path that Git names in the call's own repository.
// A worker with several folders has one repository for each, below its write root.
func resolveGitEntry(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tc tools.ToolContext,
	relPath string,
	blocked projectpaths.BlockedParent,
	check func(projectpaths.Resolved) error,
) (projectpaths.Resolved, error) {
	if tc.Source.WorkerBranchRoot != "" && len(tc.Source.Roots) > 1 {
		dir, err := projectroot.BranchDirForID(tc.Source.ActiveRootID)
		if err != nil {
			return projectpaths.Resolved{}, err
		}
		// Joined as written, so a path that leaves its project folder is still refused.
		relPath = dir + "/" + relPath
		if blocked.Replaced != "" {
			blocked.Replaced = dir + "/" + blocked.Replaced
		}
	}
	return projectpaths.ResolveWriteRootRelative(ctx, boundary, tc, relPath, blocked, check)
}
