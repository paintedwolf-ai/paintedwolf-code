package native

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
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
	// restages is set when the command stages the saved files, as git add and git
	// commit do. Where the file is there, the command goes on and reports the
	// staged text that it took.
	restages bool
	// stageChecked is set for index entries that CheckUnstaging came before, or
	// that were made from the staged text, as git apply makes them.
	stageChecked bool
	// stagedHere holds the paths that the session itself staged.
	stagedHere []string
	// taken holds the unread changes that Git may still discard, by path.
	taken map[string][]sourceview.UnseenChange
}

// settle keeps the files reserved that Git changed, and reports the unread
// changes that went with them.
func (r *gitReview) settle(ctx context.Context, result git.OperationResult) {
	var gone []sourceview.UnseenChange
	for _, file := range result.Changed {
		keepWorkerReservation(r.tc, r.paths[file.Path])
		for _, change := range r.taken[file.Path] {
			if change.StagedObject() == "" {
				gone = append(gone, change)
			}
		}
	}
	gone = append(gone, r.unstaged(ctx)...)
	sourceview.ReportReplaced(ctx, r.tc, gone...)
}

// unstaged returns the unread staged text that the index no longer holds.
func (r *gitReview) unstaged(ctx context.Context) []sourceview.UnseenChange {
	staged := map[string]sourceview.UnseenChange{}
	for path, changes := range r.taken {
		for _, change := range changes {
			if change.StagedObject() != "" {
				staged[path] = change
			}
		}
	}
	paths := slices.Sorted(maps.Keys(staged))
	now, err := git.StagedObjects(ctx, r.root, paths)
	var gone []sourceview.UnseenChange
	if err != nil {
		slog.WarnContext(ctx, "the index after a Git command is not known", "error", err)
		for _, path := range paths {
			gone = append(gone, staged[path].NotLookedFor())
		}
		return gone
	}
	for _, path := range paths {
		if change := staged[path]; now[path] != change.StagedObject() {
			gone = append(gone, change)
		}
	}
	return gone
}

// checkDiscarded stops a change that would discard an unread change. Content
// that a commit or a stash holds is not lost.
func (r *gitReview) checkDiscarded(ctx context.Context, files []git.RestoreFile) error {
	var saved []git.RestoreFile
	var unstaged []string
	for _, file := range files {
		switch {
		case !file.Before.Exists || !file.Before.Mode.IsRegular():
		case !file.IndexOnly:
			saved = append(saved, file)
		// The other stages of a conflict come from commits.
		case file.IndexStage == 0 && !r.stageChecked && file.Before.SHA256 != file.After.SHA256:
			unstaged = append(unstaged, file.Path)
		}
	}
	return r.check(ctx, saved, unstaged)
}

// check stops a change that takes unread content of the saved files away, or
// unread staged text of the unstaged paths.
func (r *gitReview) check(ctx context.Context, saved []git.RestoreFile, unstaged []string) error {
	if r.keeps || r.tc.Source.History.Reads == nil {
		return nil
	}
	var discarded []sourceview.Replaced
	paths := map[string]string{}
	uncommitted := map[string]bool{}
	if len(saved) > 0 {
		var err error
		if uncommitted, err = git.UncommittedPaths(ctx, r.root); err != nil {
			return err
		}
	}
	for _, file := range saved {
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
	staged, err := git.StagedOnly(ctx, r.root, unstaged)
	if err != nil {
		return err
	}
	for _, text := range staged {
		resolved, err := resolveGitReviewTarget(ctx, r.tc, r.boundary, r.tool, git.RestoreFile{Path: text.Path, IndexOnly: true})
		if err != nil {
			return err
		}
		info, statErr := os.Lstat(resolved.Abs)
		discarded = append(discarded, sourceview.Replaced{Abs: resolved.Abs, Restaged: r.restages && statErr == nil && !info.IsDir(), SHA256: text.Content.SHA256, Content: text.Content.Bytes,
			StagedObject: text.Object, StagedHere: slices.Contains(r.stagedHere, text.Path)})
		paths[resolved.Abs] = text.Path
	}
	checked, err := sourceview.CheckReplaced(ctx, r.tc, r.root, discarded...)
	r.taken = map[string][]sourceview.UnseenChange{}
	for _, change := range checked.Changes() {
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
		if file.Before.Mode.IsDir() || file.After.Mode.IsDir() {
			preview.PreviewNote = submoduleNote(file.Before.ObjectID, file.After.ObjectID)
		} else if file.Before.ObjectID != "" || file.After.ObjectID != "" {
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
