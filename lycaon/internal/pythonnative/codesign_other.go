//go:build !darwin

package pythonnative

import (
	"context"
	"errors"
)

// RunCodesign fails closed on non-macOS hosts where Apple codesign is absent.
func RunCodesign(_ context.Context, _ ...string) ([]byte, error) {
	return nil, errors.New("codesign verification is only supported on darwin")
}
