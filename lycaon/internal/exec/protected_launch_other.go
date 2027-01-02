//go:build !linux

package exec

import (
	"errors"
	"os"
	"os/exec"
)

func relayThroughBroker(*exec.Cmd) error { return nil }

// relayedCommand reports a command that is the broker relay, which only the
// protected Linux launch uses.
func relayedCommand(*exec.Cmd) bool { return false }

func attachExitReport(*exec.Cmd) (read, write *os.File, err error) {
	return nil, nil, errors.ErrUnsupported
}

func exitConfirmed(*os.File, *os.ProcessState) bool { return false }
