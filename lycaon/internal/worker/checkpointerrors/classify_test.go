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
		name     string
		sentinel checkpoint.Error
		wantCode policycode.Code
	}{
		{"ErrCheckpointNotFound", checkpoint.ErrCheckpointNotFound, policycode.OverlayPromoteCheckpointUnavailable},
		{"ErrContentChanged", checkpoint.ErrContentChanged, policycode.OverlayPromoteCheckpointUnavailable},
		{"ErrCheckpointGitBoundary", checkpoint.ErrCheckpointGitBoundary, policycode.OverlayPromoteCheckpointUnavailable},
		{"ErrUnknownSpelling", checkpoint.ErrUnknownSpelling, policycode.OverlayPromoteCheckpointUnavailable},
		{"ErrTransactionUnfinished", checkpoint.ErrTransactionUnfinished, policycode.OverlayPromoteCheckpointUnavailable},
		{"ErrStalePreviewTargetChanged", checkpoint.ErrStalePreviewTargetChanged, policycode.OverlayPromotePreviewStale},
		{"ErrStalePreviewCheckpointChanged", checkpoint.ErrStalePreviewCheckpointChanged, policycode.OverlayPromotePreviewStale},
		{"ErrUnresolvedConflict", checkpoint.ErrUnresolvedConflict, policycode.OverlayPromoteResolutionsRequired},
		{"ErrSharedTarget", checkpoint.ErrSharedTarget, policycode.OverlayPromoteResolutionsRequired},
		{"ErrCheckpointRefConflict", checkpoint.ErrCheckpointRefConflict, policycode.OverlayPromoteGitRefConflict},
		{"ErrUnauthorizedGitDir", checkpoint.ErrUnauthorizedGitDir, policycode.OverlayPromoteGitDirUnauthorized},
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
				got := Translate(input, map[string]any{"job_id": "job-1"}, nil)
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

	other := errors.New("unrelated host error")
	if got := Translate(other, map[string]any{"job_id": "job-1"}, nil); !errors.Is(got, other) || toolrejection.AsToolReject(got) != nil {
		t.Fatalf("non-checkpoint error was rewritten: %v", got)
	}
}
