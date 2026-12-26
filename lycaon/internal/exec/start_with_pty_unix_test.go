//go:build unix

package exec

import (
	"os"
	"os/exec"
)

// startWithPTY starts a helper program on a terminal of its own.
func startWithPTY(cmd *exec.Cmd, size WinSize) (*os.File, error) {
	main, terminal, err := openPTY(size)
	if err != nil {
		return nil, err
	}
	defer func() { _ = terminal.Close() }()
	if err := startOnTerminal(cmd, terminal); err != nil {
		_ = main.Close()
		return nil, err
	}
	return main, nil
}
