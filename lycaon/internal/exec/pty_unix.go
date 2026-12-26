//go:build unix

package exec

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
)

// resizePTY sets the main window size.
func resizePTY(main *os.File, size WinSize) error {
	return pty.Setsize(main, &pty.Winsize{Cols: size.Cols, Rows: size.Rows})
}

// openPTY allocates a terminal and returns its controller and the terminal.
func openPTY(size WinSize) (main, terminal *os.File, err error) {
	main, terminal, err = pty.Open()
	if err != nil {
		return nil, nil, fmt.Errorf("open pty: %w", err)
	}
	if err := resizePTY(main, size); err != nil {
		_ = main.Close()
		_ = terminal.Close()
		return nil, nil, fmt.Errorf("size pty: %w", err)
	}
	return main, terminal, nil
}

// startOnTerminal starts cmd on terminal in a session of its own.
func startOnTerminal(cmd *exec.Cmd, terminal *os.File) error {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	if relayedCommand(cmd) {
		// The supervisor the broker starts takes the terminal as its own
		// session's; the relay standing in for it leads a session without
		// one, so the terminal's signals reach only the program on it.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	} else {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Setsid, cmd.SysProcAttr.Setctty = true, true
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start pty: %w", err)
	}
	return nil
}

func (p *ptySession) Resize(size WinSize) error {
	if p.main == nil {
		return fmt.Errorf("pty main closed")
	}
	return resizePTY(p.main, normalizeWinSize(size))
}
