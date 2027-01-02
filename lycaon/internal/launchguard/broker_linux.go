//go:build linux

package launchguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/launchbroker"
)

// The broker starts programs that must not run inside the protected
// namespace: unconfined engine launches, terminals and desktop handlers. It
// is the broker agent, the caller in the initial user namespace sharing the
// launch's mount namespace, so whatever it starts has exactly the authority
// any program the caller runs has, sees the running generation at the logical
// installation root, and has no authority over the protected processes. Only
// protected processes hold its socket. The protocol is launchbroker's.

// maxConcurrentBrokerCalls bounds the simultaneous active calls one launch's
// broker agent accepts, preventing a runaway caller from exhausting file
// descriptors or process slots.
const maxConcurrentBrokerCalls = 128

// brokerCall is one started program the broker agent's reaper reports on.
type brokerCall struct {
	channel int
	pid     int
	detach  bool
	// abandoned marks a call whose caller closed the channel first.
	abandoned bool
}

// errProgramNotFound distinguishes a missing executable (or absent PATH entry)
// from other ENOENT failures such as a missing working directory.
var errProgramNotFound = errors.New("broker program not found")

// startBrokered forks the requested program with the request's streams and
// extra descriptors.
func startBrokered(request launchbroker.Request, fds []int) (int, error) {
	path := request.Argv[0]
	switch {
	case !strings.Contains(path, "/"):
		resolved, err := lookPath(path, request.Environment)
		if err != nil {
			return 0, err
		}
		path = resolved
	case !filepath.IsAbs(path) || filepath.Clean(path) != path:
		return 0, errors.New("broker program path must be absolute and clean")
	}
	files := make([]uintptr, 0, len(fds)-1)
	for i, fd := range fds[1:] {
		if i >= 3 && request.ExtraFileLayout != "" && request.ExtraFileLayout[i-3] == '0' {
			files = append(files, ^uintptr(0))
		} else {
			files = append(files, uintptr(fd))
		}
	}
	attributes := &syscall.ProcAttr{
		Dir:   request.Dir,
		Env:   request.Environment,
		Files: files,
		Sys:   &syscall.SysProcAttr{Setsid: true, Setctty: request.Terminal, Ctty: 0},
	}
	// #nosec G204 -- the broker intentionally executes the validated host-program request without a shell.
	pid, err := syscall.ForkExec(path, request.Argv, attributes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
				return 0, fmt.Errorf("%w: %w", errProgramNotFound, err)
			}
		}
		return 0, err
	}
	return pid, nil
}

// lookPath resolves a program name through the request's own PATH.
func lookPath(name string, environment []string) (string, error) {
	path := ""
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		if executableCandidate(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: %s: not found on the request's PATH: %w", errProgramNotFound, name, os.ErrNotExist)
}

// executableCandidate runs in the same namespace as the caller's program.
func executableCandidate(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil
}
