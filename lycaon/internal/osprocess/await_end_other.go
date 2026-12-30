//go:build !darwin && !linux

package osprocess

import (
	"context"
	"errors"
)

// AwaitEnd cannot observe another process on this platform.
func (Incarnation) AwaitEnd(context.Context) error { return errors.ErrUnsupported }
