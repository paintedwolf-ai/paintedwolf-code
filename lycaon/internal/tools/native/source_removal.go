package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m agentMutation) removalKind() fseffect.RemovalKind {
	switch {
	case m.IsDir:
		return fseffect.RemoveFolder
	case m.IsLink:
		return fseffect.RemoveLink
	default:
		return fseffect.RemoveFile
	}
}

// Capture the directory before review. A later identity cannot authorize a replacement tree.
func selectedFolder(abs string) (string, error) {
	id, err := fspath.EntryIdentity(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errMutationSnapshotMoved
	}
	return id, nil
}

func measureAgentRemoval(ctx context.Context, tc tools.ToolContext, target mutationTarget, mutation *agentMutation, display string) error {
	if mutation.IsDir && mutation.RemovalIdentity == "" {
		id, err := selectedFolder(target.Abs)
		if err != nil {
			return err
		}
		mutation.RemovalIdentity = id
	}
	if _, ok := recoverableRemoval(tc, *mutation); !ok {
		return nil
	}
	if mutation.Memory == nil {
		// A program's own changes come without one, and a folder is measured.
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		if err != nil {
			return err
		}
		if mutation.Memory, err = toolcontract.NewProgramMemory(limits); err != nil {
			return err
		}
	}
	canMoveAside, err := tc.Source.SourceMutations.CanMoveAside(ctx, target.Location)
	if err != nil {
		return err
	}
	if canMoveAside {
		if mutation.RemovalSnapshot != nil || mutation.Unrecoverable {
			return projectsource.ErrSourceMutationDiverged
		}
		return nil
	}
	snapshot, err := tc.Source.SourceMutations.InspectRemoval(ctx, target.Location, mutation.Memory)
	if err != nil {
		return err
	}
	if err := verifyEntrySnapshot(ctx, target.Location, mutation.BeforeSHA256, mutation.IsDir); err != nil {
		return err
	}
	mutation.RemovalSnapshot, mutation.BeforeSize = &snapshot, snapshot.Bytes
	mutation.Unrecoverable = true
	mutation.MetadataChange, err = permanentRemovalNote(ctx, display, mutation)
	return err
}

func permanentRemovalNote(ctx context.Context, display string, mutation *agentMutation) (string, error) {
	snapshot := mutation.RemovalSnapshot
	return guidance.RenderGuidance(ctx, "utility/source-remove-permanent", map[string]any{"path": display, "size": formatDeleteByteSize(snapshot.Bytes), "files": snapshot.Files, "content_bytes": snapshot.Bytes, "recovery_bytes": snapshot.RecoveryBytes, "recovery_size": formatDeleteByteSize(snapshot.RecoveryBytes), "recovery_known": snapshot.RecoverySizeKnown})
}

// A failed recovery capability is not consent to delete permanently. Recheck
// the selected content, then use the same explicit recovery-loss review.
func reviewUnavailableRemoval(ctx context.Context, tc tools.ToolContext, target mutationTarget, mutation *agentMutation) error {
	before := mutation.RemovalSnapshot
	current, err := tc.Source.SourceMutations.InspectRemoval(ctx, target.Location, mutation.Memory)
	if err != nil {
		return err
	}
	if before != nil {
		if before.Identity != current.Identity || before.TreeSHA != current.TreeSHA || before.Bytes != current.Bytes || before.Files != current.Files || before.RecoveryBytes != current.RecoveryBytes || before.RecoverySizeKnown != current.RecoverySizeKnown {
			return projectsource.ErrSourceMutationDiverged
		}
	} else if err := verifyEntrySnapshot(ctx, target.Location, mutation.BeforeSHA256, mutation.IsDir); err != nil {
		return err
	}
	mutation.RemovalSnapshot, mutation.BeforeSize, mutation.Unrecoverable = &current, current.Bytes, true
	mutation.MetadataChange, err = permanentRemovalNote(ctx, target.Location.Rel, mutation)
	if err != nil {
		return err
	}
	if mutation.IsDir && mutation.Repositories == 0 {
		stores, err := storesIn(ctx, target.Abs)
		if err != nil {
			return err
		}
		mutation.Repositories = repositoriesToAsk(tc, *mutation, stores)
	}
	if err := addRepositoryNote(ctx, target.Location.Rel, mutation); err != nil {
		return err
	}
	return reviewAgentMutation(ctx, tc, *mutation, target.Location, fseffect.Location{}, true)
}

// treeRemoval is one prepared removal of a folder with everything in it.
type treeRemoval struct {
	mutation agentMutation
	policies []policyRemoval
	release  func()
}

func prepareTreeRemoval(ctx context.Context, tc tools.ToolContext, target mutationTarget, display string, summary deleteTreeSummary, memory *toolcontract.ProgramMemory) (treeRemoval, error) {
	removal := treeRemoval{release: func() {}, mutation: agentMutation{
		Memory: memory, Inside: target.Inside, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, MovedToAbsPath: target.MovedTo, BeforeSize: summary.bytes,
		IsDir: true, Recursive: true, RemovalIdentity: summary.identity,
	}}
	if summary.identity == "" {
		return removal, errMutationSnapshotMoved
	}
	if err := measureAgentRemoval(ctx, tc, target, &removal.mutation, display); err != nil {
		return removal, err
	}
	removal.mutation.Repositories = repositoriesToAsk(tc, removal.mutation, summary.stores)
	if err := addRepositoryNote(ctx, display, &removal.mutation); err != nil {
		return removal, err
	}
	// The instruction files in the tree belong to the same question.
	var err error
	removal.policies, removal.release, err = preparePolicyRemovals(ctx, tc, summary.policyTargets, memory)
	for _, policy := range removal.policies {
		removal.mutation.Inside = append(slices.Clip(removal.mutation.Inside), policy.change)
		removal.mutation.ReviewedFiles = append(removal.mutation.ReviewedFiles, policy.reviewed)
	}
	return removal, err
}

// review asks about the folder and its instruction files together, and checks
// that they are still what the question showed.
func (r treeRemoval) review(ctx context.Context, tc tools.ToolContext, folder fseffect.Location) error {
	if err := reviewAgentMutation(ctx, tc, r.mutation, folder, fseffect.Location{}, r.mutation.MetadataChange != ""); err != nil {
		return err
	}
	for _, policy := range r.policies {
		if err := verifyEntrySnapshot(ctx, policy.location, policy.reviewed.SHA256, false); err != nil {
			return err
		}
	}
	return nil
}

func removeAgentTreeWithDrafts(ctx context.Context, tc tools.ToolContext, checked sourceview.Checked, target mutationTarget, display string, summary deleteTreeSummary, memory *toolcontract.ProgramMemory, afterReview func() error) error {
	removal, err := prepareTreeRemoval(ctx, tc, target, display, summary, memory)
	defer func() { removal.release() }()
	if err != nil {
		return err
	}
	mutation := removal.mutation
	reportMutationIntent(tc, mutation, target.Location, fseffect.Location{}, api.AgentIntentOperationDelete)
	if err := removal.review(ctx, tc, target.Location); err != nil {
		return err
	}
	if afterReview != nil {
		if err := afterReview(); err != nil {
			return err
		}
	}
	if err := discardAgentEntry(ctx, tc, checked, target, mutation); err != nil {
		return err
	}
	tc.RemovedPath(target.Abs)
	return nil
}

// checkMovedRepositories refuses a move that would take a repository away from a
// folder that uses it, before anything is asked about the move.
func checkMovedRepositories(ctx context.Context, tc tools.ToolContext, from projectpaths.Resolved, path string) error {
	if info, err := os.Lstat(from.Abs); err != nil || !info.IsDir() {
		return nil // The move itself reports a missing source.
	}
	stores, err := storesIn(ctx, from.Abs)
	if err != nil {
		return err
	}
	return checkStoresUnused(tc, from.Abs, treeDisplay(from, path), stores)
}

// reviewMovedRepositories asks about the repositories in a folder before a move
// copies it to another place, and returns the context that carries the answer to
// the removal after the copy.
func (t *DeleteTool) reviewMovedRepositories(ctx context.Context, tc tools.ToolContext, from, to projectpaths.Resolved, path string, memory *toolcontract.ProgramMemory) (context.Context, error) {
	if info, err := os.Lstat(from.Abs); err != nil || !info.IsDir() {
		return ctx, err
	}
	summary, err := inspectDeleteTree(ctx, t.Boundary, tc, from, tc.ProfileID(), memory, false)
	if err != nil || len(summary.stores) == 0 || tc.InSessionScratch(from.Abs) {
		return ctx, err
	}
	target := resolvedMutationTarget(from)
	target.MovedTo = to.Abs
	removal, err := prepareTreeRemoval(ctx, tc, target, treeDisplay(from, path), summary, memory)
	defer func() { removal.release() }()
	if err != nil || removal.mutation.Repositories == 0 {
		return ctx, err
	}
	m := removal.mutation
	preview := agentMutationPreview(tc, m, target.Location, fseffect.Location{})
	preview.PreviewNote = m.MetadataChange
	changes := append(slices.Clone(m.Inside), m.fileChange(preview, true))
	if err := tc.ReviewFileChanges(ctx, changes...); err != nil {
		return ctx, err
	}
	return tools.WithApprovedFileChanges(ctx, changes...), nil
}

// treeDisplay names a removed folder to a person.
func treeDisplay(resolved projectpaths.Resolved, path string) string {
	switch {
	case resolved.DisplayPath != "":
		return filepath.ToSlash(resolved.DisplayPath)
	case resolved.ScopeRel != "":
		return filepath.ToSlash(resolved.ScopeRel)
	}
	return filepath.ToSlash(path)
}

// policyRemoval is an instruction file that goes with a removed tree.
type policyRemoval struct {
	change   tools.FileChange
	location fseffect.Location
	reviewed sourceeffect.ReviewedFile
}

// preparePolicyRemovals captures the instruction files of a tree for its review.
// The tree move remains one journal and recovery operation. release frees what
// the review shows of them.
func preparePolicyRemovals(ctx context.Context, tc tools.ToolContext, targets []projectpaths.Resolved, memory *toolcontract.ProgramMemory) (out []policyRemoval, release func(), err error) {
	var held []func()
	release = func() {
		for _, free := range held {
			free()
		}
	}
	for _, target := range targets {
		before, err := captureRemovedEntry(ctx, target.EffectLocation(), memory, true)
		if err != nil {
			return nil, release, err
		}
		if before.release != nil {
			held = append(held, before.release)
		}
		free, err := memory.ReserveProgramState(ctx, int64(16<<10)+6*int64(len(before.content))+8*int64(len(target.Abs)))
		if err != nil {
			return nil, release, err
		}
		held = append(held, free)
		mutation := agentMutation{Memory: memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir, IsLink: before.isLink}
		out = append(out, policyRemoval{
			change:   mutation.fileChange(agentMutationPreview(tc, mutation, target.EffectLocation(), fseffect.Location{}), false),
			location: target.EffectLocation(),
			reviewed: sourceeffect.ReviewedFile{Rel: target.ScopeRel, SHA256: before.sha256},
		})
	}
	return out, release, nil
}

func formatDeleteByteSize(bytes int64) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}
