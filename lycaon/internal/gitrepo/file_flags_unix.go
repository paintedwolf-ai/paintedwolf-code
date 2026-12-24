//go:build !windows

package gitrepo

import (
	"os"
	"syscall"
)

// A pipe opens at once, and a terminal does not become the host's own.
const fileOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY
