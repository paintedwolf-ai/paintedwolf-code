package checkpointerrors

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestAllCheckpointSentinelErrorsMapToToolRejectionCode(t *testing.T) {
	cases := []struct {
		name       string
		sentinel   checkpoint.Error
		wantCode   policycode.Code
		wantReason string
	}{
		{"ErrCheckpointNotFound", checkpoint.ErrCheckpointNotFound, policycode.OverlayPromoteCheckpointUnavailable, "not_found"},
		{"ErrInvalidManifest", checkpoint.ErrInvalidManifest, policycode.OverlayPromoteCheckpointUnavailable, "invalid_manifest"},
		{"ErrMissingBaseBlob", checkpoint.ErrMissingBaseBlob, policycode.OverlayPromoteCheckpointUnavailable, "missing_base_blob"},
		{"ErrCorruptBlob", checkpoint.ErrCorruptBlob, policycode.OverlayPromoteCheckpointUnavailable, "corrupt_blob"},
		{"ErrOwnershipMismatch", checkpoint.ErrOwnershipMismatch, policycode.OverlayPromoteCheckpointUnavailable, "ownership_mismatch"},
		{"ErrGenerationMismatch", checkpoint.ErrGenerationMismatch, policycode.OverlayPromoteCheckpointUnavailable, "generation_mismatch"},
		{"ErrCheckpointGitBoundary", checkpoint.ErrCheckpointGitBoundary, policycode.OverlayPromoteBlocked, "git_boundary"},
		{"ErrUnknownSpelling", checkpoint.ErrUnknownSpelling, policycode.OverlayPromoteBlocked, "unknown_spelling"},
		{"ErrTransactionUnfinished", checkpoint.ErrTransactionUnfinished, policycode.OverlayPromoteBlocked, "transaction_unfinished"},
		{"ErrStalePreviewTargetChanged", checkpoint.ErrStalePreviewTargetChanged, policycode.OverlayPromotePreviewStale, "target_changed"},
		{"ErrStalePreviewCheckpointChanged", checkpoint.ErrStalePreviewCheckpointChanged, policycode.OverlayPromotePreviewStale, "checkpoint_changed"},
		{"ErrUnresolvedConflict", checkpoint.ErrUnresolvedConflict, policycode.OverlayPromoteResolutionsRequired, ""},
		{"ErrSharedTarget", checkpoint.ErrSharedTarget, policycode.OverlayPromoteResolutionsRequired, "shared_target"},
		{"ErrCheckpointRefConflict", checkpoint.ErrCheckpointRefConflict, policycode.OverlayPromoteGitRefConflict, ""},
		{"ErrUnauthorizedGitDir", checkpoint.ErrUnauthorizedGitDir, policycode.OverlayPromoteGitDirUnauthorized, ""},
	}

	for _, tc := range cases {
		for _, wrap := range []bool{false, true} {
			var input error = tc.sentinel
			label := tc.name
			if wrap {
				input = fmt.Errorf("context: %w", tc.sentinel)
				label += "/wrapped"
			}
			t.Run(label, func(t *testing.T) {
				code, reason, ok := Classify(input)
				if !ok || code != tc.wantCode || reason != tc.wantReason {
					t.Fatalf("Classify(%s) = (%q, %q, %v), want (%q, %q, true)", tc.name, code, reason, ok, tc.wantCode, tc.wantReason)
				}
				got := Translate(t.Context(), input, map[string]any{"job_id": "job-1"}, nil)
				if !errors.Is(got, tc.sentinel) {
					t.Fatalf("translated error lost sentinel %s: %v", tc.name, got)
				}
				tr := toolrejection.AsToolReject(got)
				if tr == nil {
					t.Fatalf("translated error is not a ToolReject: %T %v", got, got)
				}
				if tr.Code != tc.wantCode {
					t.Fatalf("ToolReject.Code = %q, want %q", tr.Code, tc.wantCode)
				}
				ref, ok := guidance.RefusalFromError(got)
				if !ok || ref.Code() != tc.wantCode {
					t.Fatalf("RefusalFromError = (%+v, %v), want code %q", ref, ok, tc.wantCode)
				}
			})
		}
	}

	nonLanding := []struct {
		name     string
		sentinel checkpoint.Error
	}{
		{"ErrOverlayFileLimitExceeded", checkpoint.ErrOverlayFileLimitExceeded},
		{"ErrOverlayByteLimitExceeded", checkpoint.ErrOverlayByteLimitExceeded},
		{"ErrContentChanged", checkpoint.ErrContentChanged},
		{"ErrRetentionFailed", checkpoint.ErrRetentionFailed},
		{"UnknownCheckpointError", checkpoint.Error("checkpoint: unexpected future sentinel")},
	}
	for _, tc := range nonLanding {
		t.Run(tc.name+"/not_classified_for_landing", func(t *testing.T) {
			if code, reason, ok := Classify(tc.sentinel); ok || code != (policycode.Code{}) || reason != "" {
				t.Fatalf("Classify(%s) = (%q, %q, %v), want unclassified", tc.name, code, reason, ok)
			}
			got := Translate(t.Context(), tc.sentinel, map[string]any{"job_id": "job-1"}, nil)
			if !errors.Is(got, tc.sentinel) || toolrejection.AsToolReject(got) != nil {
				t.Fatalf("non-landing checkpoint error %s was wrapped as ToolReject: %v", tc.name, got)
			}
		})
	}

	other := errors.New("unrelated host error")
	if got := Translate(t.Context(), other, map[string]any{"job_id": "job-1"}, nil); !errors.Is(got, other) || toolrejection.AsToolReject(got) != nil {
		t.Fatalf("non-checkpoint error was rewritten: %v", got)
	}
}
