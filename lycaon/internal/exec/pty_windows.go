//go:build windows

package exec

import (
	"fmt"
	"os"
	"os/exec"
)

// openPTY has no Windows backend; every start returns a typed unsupported error.
func openPTY(WinSize) (main, terminal *os.File, err error) {
	return nil, nil, fmt.Errorf("%w: ConPTY not yet supported", ErrPTYUnsupported)
}

func startOnTerminal(*exec.Cmd, *os.File) error { return ErrPTYUnsupported }
