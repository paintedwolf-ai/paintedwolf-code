//go:build !darwin

package pythonnative

import "errors"

// RunCodesign fails closed on non-macOS hosts where Apple codesign is absent.
func RunCodesign(_ ...string) ([]byte, error) {
	return nil, errors.New("codesign verification is only supported on darwin")
}
