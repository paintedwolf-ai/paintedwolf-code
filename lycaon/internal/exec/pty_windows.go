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

func (p *ptySession) Resize(size WinSize) error {
	_ = size
	return fmt.Errorf("%w: ConPTY not yet supported", ErrPTYUnsupported)
}
