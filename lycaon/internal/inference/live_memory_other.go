//go:build !darwin || !arm64 || !cgo

package inference

import "errors"

// ReadLiveMemory reports when the Apple Silicon probe is unavailable.
func ReadLiveMemory() (LiveMemory, error) {
	return LiveMemory{}, errors.ErrUnsupported
}
