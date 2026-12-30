// Package checkpointerrors maps layeredfs/checkpoint sentinel errors to
// structured policy rejections at promotion and preview boundaries.
package checkpointerrors

import (
	"errors"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Classify maps every layeredfs/checkpoint sentinel error to a structured
// policycode rejection and optional machine reason token.
func Classify(err error) (code policycode.Code, reason string, ok bool) {
	var cpErr checkpoint.Error
	if !errors.As(err, &cpErr) {
		return policycode.Code{}, "", false
	}
	switch cpErr {
	case checkpoint.ErrStalePreviewTargetChanged:
		return policycode.OverlayPromotePreviewStale, "target_changed", true
	case checkpoint.ErrStalePreviewCheckpointChanged:
		return policycode.OverlayPromotePreviewStale, "checkpoint_changed", true
	case checkpoint.ErrUnresolvedConflict:
		return policycode.OverlayPromoteResolutionsRequired, "", true
	case checkpoint.ErrSharedTarget:
		return policycode.OverlayPromoteResolutionsRequired, "shared_target", true
	case checkpoint.ErrCheckpointRefConflict:
		return policycode.OverlayPromoteGitRefConflict, "", true
	case checkpoint.ErrUnauthorizedGitDir:
		return policycode.OverlayPromoteGitDirUnauthorized, "", true
	case checkpoint.ErrCheckpointNotFound:
		return policycode.OverlayPromoteCheckpointUnavailable, "not_found", true
	case checkpoint.ErrInvalidManifest:
		return policycode.OverlayPromoteCheckpointUnavailable, "invalid_manifest", true
	case checkpoint.ErrMissingBaseBlob:
		return policycode.OverlayPromoteCheckpointUnavailable, "missing_base_blob", true
	case checkpoint.ErrCorruptBlob:
		return policycode.OverlayPromoteCheckpointUnavailable, "corrupt_blob", true
	case checkpoint.ErrOwnershipMismatch:
		return policycode.OverlayPromoteCheckpointUnavailable, "ownership_mismatch", true
	case checkpoint.ErrGenerationMismatch:
		return policycode.OverlayPromoteCheckpointUnavailable, "generation_mismatch", true
	case checkpoint.ErrOverlayFileLimitExceeded:
		return policycode.OverlayPromoteCheckpointUnavailable, "overlay_file_limit_exceeded", true
	case checkpoint.ErrOverlayByteLimitExceeded:
		return policycode.OverlayPromoteCheckpointUnavailable, "overlay_byte_limit_exceeded", true
	case checkpoint.ErrContentChanged:
		return policycode.OverlayPromoteCheckpointUnavailable, "content_changed", true
	case checkpoint.ErrRetentionFailed:
		return policycode.OverlayPromoteCheckpointUnavailable, "retention_failed", true
	case checkpoint.ErrCheckpointGitBoundary:
		return policycode.OverlayPromoteCheckpointUnavailable, "git_boundary", true
	case checkpoint.ErrUnknownSpelling:
		return policycode.OverlayPromoteCheckpointUnavailable, "unknown_spelling", true
	case checkpoint.ErrTransactionUnfinished:
		return policycode.OverlayPromoteCheckpointUnavailable, "transaction_unfinished", true
	default:
		return policycode.OverlayPromoteCheckpointUnavailable, "", true
	}
}

// Translate wraps a checkpoint sentinel error into a structured rejection while
// preserving the underlying sentinel for errors.Is callers.
func Translate(err error, data map[string]any, formatter *guidance.StaticRejectFormatter) error {
	if err == nil {
		return nil
	}
	if toolrejection.AsToolReject(err) != nil {
		return err
	}
	if _, ok := guidance.RefusalFromError(err); ok {
		return err
	}
	code, reason, ok := Classify(err)
	if !ok {
		return err
	}
	if reason != "" {
		if data == nil {
			data = map[string]any{}
		}
		data["reason"] = reason
	}
	return toolrejection.FormatDecisionRejectWithCause(code, data, err, formatter)
}
