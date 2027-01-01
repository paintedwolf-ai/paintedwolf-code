package native

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// applyPinnedStream lands large raw output without materializing it. The caller
// validated the pinned admission; document writes retain the bounded text door.
func (t *WriteTool) applyPinnedStream(ctx context.Context, input WriteInput, tc tools.ToolContext, resolved projectpaths.Resolved, revisions ExecutionRevisions, review ContentReview) (WriteResult, error) {
	st, current, err := captureDestinationRevision(ctx, tc, resolved)
	if err != nil {
		return WriteResult{}, err
	}
	if !current.Same(input.Destination) {
		return WriteResult{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Current: current}
	}
	if st.Editor != nil {
		return WriteResult{}, sourceview.MutationSizeReject("write", resolved.DisplayPath, input.SourceBytes)
	}
	admitSources := func() error { return revisions.Verify(ctx, tc, input.Sources...) }
	if err := admitSources(); err != nil {
		return WriteResult{}, err
	}
	if review != nil {
		beforeSummary := revisionBinarySummary(current)
		afterSummary := fmt.Sprintf("Binary or large stream (%d bytes)", input.SourceBytes)
		if input.Append && current.Mode != toolcontract.AbsentRevision {
			afterSummary = fmt.Sprintf("Append stream (%d bytes, total %d bytes)", input.SourceBytes, current.ContentBytes+input.SourceBytes)
		}
		if err := review.ApproveBinary(ctx, beforeSummary, afterSummary, tc); err != nil {
			return WriteResult{}, err
		}
	}
	var digest string
	resultBytes := input.SourceBytes
	var commitErr error
	if input.Append && current.Mode != toolcontract.AbsentRevision {
		landed, err := landPinnedAppend(ctx, tc, resolved, input.Destination, input.Source, input.SourceBytes, admitSources)
		if err != nil && !landed.committed {
			return WriteResult{}, err
		}
		digest, resultBytes, commitErr = landed.publishedSHA256, int64(landed.bytes), err
	} else {
		result, err := applyAgentStream(ctx, tc, agentStreamRequest{Target: resolvedMutationTarget(resolved), Source: io.LimitReader(input.Source, input.SourceBytes+1), Mode: newEntryMode(input.Mode),
			BeforeCommit: func(current fseffect.Target, staged fseffect.Result) error {
				if staged.Bytes != input.SourceBytes {
					return errors.New("exact write stream length changed")
				}
				if err := verifyRawBase(current, resolved.DisplayPath, input.Destination.DiskSHA256); err != nil {
					return &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Cause: err}
				}
				return admitSources()
			}})
		if err != nil && !result.Publication.Committed() {
			return WriteResult{}, err
		}
		digest, commitErr = result.SHA256, err
	}
	afterSuccessfulMutationResolved(ctx, tc, resolved)
	return WriteResult{Path: resolved.DisplayPath, Appended: input.Append, InputBytes: int(input.SourceBytes), ResultBytes: int(resultBytes),
		Accepted: true, Saved: true, PublishedSHA256: digest}, commitErr
}

func revisionBinarySummary(current toolcontract.ExecutionRevision) *string {
	if current.Mode == toolcontract.AbsentRevision {
		return nil
	}
	summary := fmt.Sprintf("Existing content (%d bytes, sha256 %s)", current.ContentBytes, current.DiskSHA256)
	return &summary
}
