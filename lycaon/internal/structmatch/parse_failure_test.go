package structmatch

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestCanceledPatternPreservesParserFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ValidatePattern(ctx, "go", "f($A)")
	var failure *tsparse.Failure
	if !errors.As(err, &failure) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pattern = %v", err)
	}
}
