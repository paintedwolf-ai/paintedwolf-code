package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

// contentReviewer holds staged bytes that no comparison shows.
type contentReviewer func(context.Context, hitl.UncomparedContent) error

func (r contentReviewer) review(ctx context.Context, before agentFileEvidence, staged fseffect.Result) error {
	if r == nil {
		return nil
	}
	change := hitl.UncomparedContent{
		ContentApplyUncompared: api.ContentApplyUncompared{AfterBytes: staged.Bytes},
		AfterSHA256:            staged.SHA256,
	}
	if before.exists {
		change.BeforeBytes, change.BeforeSHA256 = &before.size, before.sha256
	}
	return r(ctx, change)
}

// reviewBytes asks about content that the text gate cannot take.
func (t *WriteTool) reviewBytes(tctx tools.ToolContext, resolved projectpaths.Resolved) contentReviewer {
	return func(ctx context.Context, change hitl.UncomparedContent) error {
		change.Reason = api.ContentApplyUncomparedNotText
		if change.AfterBytes > readcaps.MaxMutationBytes || (change.BeforeBytes != nil && *change.BeforeBytes > readcaps.MaxMutationBytes) {
			change.Reason = api.ContentApplyUncomparedTooLarge
		}
		return t.reviewUncompared(ctx, tctx, resolved, change)
	}
}

// reviewSameText asks about bytes that change while their text stays the same.
func (t *WriteTool) reviewSameText(tctx tools.ToolContext, resolved projectpaths.Resolved) contentReviewer {
	return func(ctx context.Context, change hitl.UncomparedContent) error {
		change.Reason = api.ContentApplyUncomparedSameText
		return t.reviewUncompared(ctx, tctx, resolved, change)
	}
}

// reviewSavedBytes asks the same about an open document's saved file, before the
// document takes the bytes over.
func (t *WriteTool) reviewSavedBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, savedSHA256 string, finished []byte) error {
	info, err := os.Stat(resolved.Abs)
	if err != nil {
		return err
	}
	size, sum := info.Size(), sha256.Sum256(finished)
	return t.reviewSameText(tctx, resolved)(ctx, hitl.UncomparedContent{
		ContentApplyUncompared: api.ContentApplyUncompared{BeforeBytes: &size, AfterBytes: int64(len(finished))},
		BeforeSHA256:           savedSHA256, AfterSHA256: hex.EncodeToString(sum[:]),
	})
}

func (t *WriteTool) reviewUncompared(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, change hitl.UncomparedContent) error {
	if t.ContentApply == nil {
		return nil
	}
	return t.ContentApply.ReviewUncompared(ctx, toolcontract.ToolWrite, resolved.DisplayPath, change, tctx)
}
