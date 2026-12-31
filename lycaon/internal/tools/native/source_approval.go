package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func reviewAgentMutation(ctx context.Context, tc tools.ToolContext, m agentMutation, target, from fseffect.Location, metadata bool) error {
	preview := agentMutationPreview(tc, m, target, from)
	if metadata {
		preview.PreviewNote = m.MetadataChange
	}
	if err := tc.ReviewFileChanges(ctx, m.fileChange(preview, metadata)); err != nil {
		return err
	}
	verifyTarget := verifyMutationSnapshot
	if m.Op == api.SourceChangeOpDelete || m.Op == api.SourceChangeOpRename || m.IsLink {
		// A removed or replaced entry is the entry itself, never a link's target.
		verifyTarget = verifyEntrySnapshot
	}
	if !m.BeforeFromDraft {
		if err := verifyTarget(ctx, target, m.BeforeSHA256, m.IsDir); err != nil {
			return err
		}
	}
	if m.FromAbsPath != "" && !m.AfterFromDraft {
		return verifyMutationSnapshot(ctx, from, m.AfterSHA256, m.IsDir)
	}
	return nil
}

// fileChange is the mutation as a person reviews it.
func (m agentMutation) fileChange(preview api.ApprovalFileChange, metadata bool) tools.FileChange {
	change := tools.FileChange{Preview: preview, Path: m.AbsPath, FromPath: m.FromAbsPath, RecoveryLoss: m.Unrecoverable, Removes: m.Op == api.SourceChangeOpDelete, Folder: m.IsDir}
	switch {
	case m.Op == api.SourceChangeOpDelete:
		change.Kind = hitl.FileRemoval
	case m.Op == api.SourceChangeOpRename:
		change.Kind = hitl.FileMove
	case m.IsLink:
		change.Kind = hitl.FileLink
	case metadata:
		change.Kind = hitl.FileMetadata
	}
	return change
}

func reviewHeldAgentMutation(ctx context.Context, tc tools.ToolContext, m agentMutation, target fseffect.Location, held fseffect.Target) error {
	preview := agentMutationPreview(tc, m, target, fseffect.Location{})
	if err := tc.ReviewFileChanges(ctx, m.fileChange(preview, false)); err != nil {
		return err
	}
	return verifyHeldMutationSnapshot(ctx, target, held, m.BeforeSHA256)
}

func verifyMutationSnapshot(ctx context.Context, location fseffect.Location, expected string, directory bool) error {
	current, err := captureAgentFileAt(location, ctx, nil, false)
	return snapshotMatches(location, current, err, expected, directory)
}

// The staged replacement has already revalidated its reviewed parent before
// this check. Read the actual target beneath that held descriptor.
func verifyHeldMutationSnapshot(ctx context.Context, location fseffect.Location, target fseffect.Target, expected string) error {
	file, err := target.Open()
	var current agentFileEvidence
	if err == nil {
		current, err = captureAgentFile(ctx, file, nil, false)
	} else if os.IsNotExist(err) {
		err = nil
	}
	return snapshotMatches(location, current, err, expected, false)
}

func verifyEntrySnapshot(ctx context.Context, location fseffect.Location, expected string, directory bool) error {
	current, err := captureRemovedEntry(ctx, location, nil, false)
	return snapshotMatches(location, current, err, expected, directory)
}

// errMutationSnapshotMoved marks a target that changed while its mutation was
// prepared or reviewed.
var errMutationSnapshotMoved = errors.New("file changed while preparing or reviewing the change")

func snapshotMatches(location fseffect.Location, current agentFileEvidence, err error, expected string, directory bool) error {
	if err != nil {
		return err
	}
	if current.sha256 != expected || (current.exists && current.isDir != directory) {
		return fmt.Errorf("%w: %s", errMutationSnapshotMoved, location.Rel)
	}
	return nil
}

func agentMutationPreview(tc tools.ToolContext, m agentMutation, target, from fseffect.Location) api.ApprovalFileChange {
	p := api.ApprovalFileChange{
		Path: m.AbsPath, FromPath: m.FromAbsPath, Operation: string(m.Op),
		BeforeSHA256: m.BeforeSHA256, AfterSHA256: m.AfterSHA256,
		BeforeBytes: max(m.BeforeSize, int64(len(m.Before))), AfterBytes: max(m.AfterSize, int64(len(m.After))),
	}
	for _, root := range tc.Source.Roots {
		if root.Path == target.Root {
			p.RootID, p.Path = root.ID, target.Rel
		}
		if m.FromAbsPath != "" && root.Path == from.Root {
			p.FromPath = from.Rel
		}
	}
	if m.IsDir {
		if m.MetadataChange != "" {
			p.PreviewNote = m.MetadataChange
			return p
		}
		p.PreviewNote = "This changes a directory."
		return p
	}
	var beforeNote, afterNote string
	p.Before, beforeNote = tools.FileChangeText(m.Before, p.BeforeBytes)
	p.After, afterNote = tools.FileChangeText(m.After, p.AfterBytes)
	// The review carries the reference the call named, never the value it resolves.
	p.Before, p.After = tc.Effects.Secrets.ReferenceEchoes(p.Before), tc.Effects.Secrets.ReferenceEchoes(p.After)
	if beforeNote != "" {
		p.PreviewNote = beforeNote
	}
	if afterNote != "" {
		p.PreviewNote = afterNote
	}
	if p.PreviewNote == "" && m.BeforeSHA256 != "" && m.AfterSHA256 != "" && m.BeforeSHA256 != m.AfterSHA256 && p.Before == p.After {
		p.PreviewNote = "Encoded file bytes change; decoded text is unchanged."
	}
	return p
}

// unversionedReplacement describes the removal of the file that mutation
// replaces, when source history cannot hold it.
func unversionedReplacement(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mutation agentMutation) (agentMutation, bool, error) {
	if mutation.Op != api.SourceChangeOpWrite || mutation.BeforeSize <= sourceblob.MaxRevisionContentBytes {
		return agentMutation{}, false, nil
	}
	if info, err := os.Lstat(target.Abs); err != nil || !info.Mode().IsRegular() {
		return agentMutation{}, false, err
	}
	replaced := agentMutation{Memory: mutation.Memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
		BeforeSHA256: mutation.BeforeSHA256, BeforeSize: mutation.BeforeSize}
	if _, ok := recoverableRemoval(tctx, replaced); !ok {
		return agentMutation{}, false, nil
	}
	return replaced, true, measureAgentRemoval(ctx, tctx, target, &replaced, target.Location.Rel)
}

// PrepareRemovalFileChange builds the exact FileChange (including RecoveryLoss
// measured by measureAgentRemoval) that RemovePath and removeAgentPath review.
func PrepareRemovalFileChange(ctx context.Context, tctx tools.ToolContext, rootDir, relPath string) (tools.FileChange, error) {
	rel := filepath.FromSlash(relPath)
	target := mutationTarget{
		Abs:      filepath.Join(rootDir, rel),
		Location: fseffect.Location{Root: rootDir, Rel: rel},
	}
	before, err := captureRemovedEntry(ctx, target.Location, nil, true)
	if err != nil {
		return tools.FileChange{}, err
	}
	if before.release != nil {
		defer before.release()
	}
	mutation := agentMutation{
		Op:           api.SourceChangeOpDelete,
		AbsPath:      target.Abs,
		Before:       before.content,
		BeforeSHA256: before.sha256,
		BeforeSize:   before.size,
		IsDir:        before.isDir,
		IsLink:       before.isLink,
	}
	if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
		return tools.FileChange{}, err
	}
	preview := agentMutationPreview(tctx, mutation, target.Location, fseffect.Location{})
	return mutation.fileChange(preview, mutation.Unrecoverable), nil
}

func currentDiskRevision(role toolcontract.ExecutionRevisionRole, rootID, rel, sha string, size int64) toolcontract.ExecutionRevision {
	return toolcontract.ExecutionRevision{
		Role:           role,
		Mode:           toolcontract.PublishedDiskRevision,
		Basis:          toolcontract.CapturedRevision,
		RootID:         rootID,
		Path:           rel,
		DiskSHA256:     sha,
		Representation: toolcontract.OriginalEncodedBytes,
		ContentSHA256:  sha,
		ContentBytes:   size,
	}
}
