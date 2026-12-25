package sourceapi

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestSourcePreparationFailureSeparatesStorageFromViewCapacity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		code    wire.SourceViewFailureCode
		message string
	}{
		{"disk", syscall.ENOSPC, wire.SourceViewFailureCodeResourceLimit, sourceStorageFullMessage},
		{"wrapped preparation", &sourcetree.PreparationError{Err: syscall.EDQUOT}, wire.SourceViewFailureCodeResourceLimit, sourceStorageFullMessage},
		{"views", pagedview.ErrBudget, wire.SourceViewFailureCodeResourceLimit, sourceViewCapacityMessage},
		{"expired", pagedview.ErrExpired, wire.SourceViewFailureCodeExpired, "The retained source presentation expired. Reopen it to continue."},
		{"confinement unavailable", fmt.Errorf("document core confinement: %w", confine.ErrNotConfined), wire.SourceViewFailureCodeConfinementUnavailable, sourceConfinementUnavailableMessage},
		{"other", errors.New("internal cause"), wire.SourceViewFailureCodePreparationFailed, "Tree unavailable."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := sourcePreparationFailure(&httpio.Responder{}, tc.err, "Tree unavailable.")
			if result.Code != tc.code || result.Message != tc.message {
				t.Fatalf("failure = %+v", result)
			}
		})
	}
}
