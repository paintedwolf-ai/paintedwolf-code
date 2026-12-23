package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

var errNotMergeableText = errors.New("not mergeable text")

// baseText reads a file as a result started from it.
type baseText interface {
	Content(ctx context.Context, rel string) (content string, existed bool, err error)
}

// resultText reads the text files a result changes, however the host stores it.
type resultText interface {
	baseText
	// left is the file as the result leaves it; present is false when it deletes it.
	left(rel string) (content string, present bool, err error)
	// verdict is what landing the file now would do.
	verdict(ctx context.Context, rel string) promotePathVerdict
}

// openResultText opens a job's result: its checkpoint, composed with the
// unlanded results it builds on, or its workspace against the stored baseline.
func (s *MergeService) openResultText(ctx context.Context, task *api.WorkerTask, checkpointID string) (resultText, func(), error) {
	var roots []projectroot.RootRef
	if s != nil {
		roots = s.taskRootRefs(ctx, task)
	}
	promote := PromoteRootsForTask(task, roots)
	store, manifest, promoter, stored, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil {
		return nil, nil, err
	}
	if !stored {
		baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
		if err != nil {
			return nil, nil, err
		}
		return workspaceText{Reader: baseline, promote: promote, task: task}, func() { _ = baseline.Close() }, nil
	}
	if len(manifest.ParentCheckpoints) > 0 {
		plan, _, err := s.stackedPromotionPlan(ctx, task, roots, manifest, promoter)
		if err != nil {
			return nil, nil, err
		}
		manifest = plan.EffectiveManifest
	}
	files := make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		files[session.QualifyCheckpointPath(entry.Path, roots)] = entry
	}
	return checkpointText{store: store, files: files, promote: promote, task: task}, func() {}, nil
}

// workspaceText is a result still in its workspace.
type workspaceText struct {
	*workspacebaseline.Reader
	promote PromoteRoots
	task    *api.WorkerTask
}

func (w workspaceText) left(rel string) (string, bool, error) {
	_, raw, present, err := w.promote.ReadPairBytes(w.task, rel)
	if err != nil || !present {
		return "", false, err
	}
	return mergeableText(rel, raw)
}

func (w workspaceText) verdict(ctx context.Context, rel string) promotePathVerdict {
	return assessPromotePath3Way(ctx, w.promote, w.task, rel, w.Reader)
}

// checkpointText is a result stored as a checkpoint.
type checkpointText struct {
	store   *checkpoint.Store
	files   map[string]checkpoint.ManifestEntry
	promote PromoteRoots
	task    *api.WorkerTask
}

func (c checkpointText) Content(_ context.Context, rel string) (string, bool, error) {
	entry, ok := c.files[rel]
	if !ok {
		return "", false, fmt.Errorf("the result does not change %s", rel)
	}
	return c.blob(rel, entry.Base.Kind, entry.Base.SHA256)
}

func (c checkpointText) left(rel string) (string, bool, error) {
	entry, ok := c.files[rel]
	if !ok {
		return "", false, fmt.Errorf("the result does not change %s", rel)
	}
	if entry.Deleted {
		return "", false, nil
	}
	return c.blob(rel, entry.Kind, entry.Final.SHA256)
}

func (c checkpointText) blob(rel string, kind layeredfs.EntryKind, sha string) (string, bool, error) {
	switch kind {
	case layeredfs.EntryAbsent:
		return "", false, nil
	case layeredfs.EntryRegular:
		raw, err := c.store.ReadBlob(sha)
		if err != nil {
			return "", true, err
		}
		return mergeableText(rel, raw)
	default:
		return "", true, fmt.Errorf("%s: %w", rel, errNotMergeableText)
	}
}

func (c checkpointText) verdict(ctx context.Context, rel string) promotePathVerdict {
	unreadable := promotePathVerdict{isConflict: true, conflict: PromoteConflict{Path: rel, Reason: "unreadable merge inputs"}}
	now, err := projectText(c.promote, c.task, rel)
	if err != nil {
		return unreadable
	}
	left, present, err := c.left(rel)
	if err != nil {
		return unreadable
	}
	return assessPromotePathWithContent(ctx, now, left, rel, c, present, true)
}

// projectText is the project's file now, empty when there is none.
func projectText(promote PromoteRoots, task *api.WorkerTask, rel string) (string, error) {
	identity, err := promote.locateIdentity(task, rel)
	if err != nil {
		return "", err
	}
	raw, _, _, err := readOptionalPromoteFile(identity.Primary)
	if err != nil {
		return "", err
	}
	content, _, err := mergeableText(rel, raw)
	return content, err
}

func mergeableText(rel string, raw []byte) (string, bool, error) {
	text, ok := openPromoteText(raw)
	if !ok {
		return "", true, fmt.Errorf("%s: %w", rel, errNotMergeableText)
	}
	return text.content, true, nil
}
