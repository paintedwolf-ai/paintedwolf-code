//go:build darwin

package pythonnative

import (
	"context"
	"errors"
	"testing"
)

func TestRunCodesignRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := RunCodesign(ctx, "--verify", "--strict", "/usr/bin/codesign")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
