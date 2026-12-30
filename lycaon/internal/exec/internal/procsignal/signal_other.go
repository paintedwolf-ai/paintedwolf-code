//go:build !darwin && !linux

package procsignal

import (
	"errors"
	"syscall"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// Signal has no start-time incarnation check on this platform.
func Signal(osprocess.Incarnation, syscall.Signal) error { return errors.ErrUnsupported }

// SignalGroup has no start-time incarnation check on this platform.
func SignalGroup(osprocess.Incarnation, syscall.Signal) error { return errors.ErrUnsupported }
