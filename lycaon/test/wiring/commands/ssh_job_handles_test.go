//go:build unix

package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// sshJobHandles names the descriptors of this process that belong to a mediated
// SSH command: its service's sockets and its connections to the server at port.
// Every other part of the host opens and keeps descriptors at its own pace.
func sshJobHandles(t *testing.T, port uint16) []string {
	t.Helper()
	var held []string
	for fd := range openDescriptors(t) {
		for _, end := range []func(int) (unix.Sockaddr, error){unix.Getsockname, unix.Getpeername} {
			address, err := end(fd)
			if unixAddress, ok := address.(*unix.SockaddrUnix); err == nil && ok && filepath.Base(unixAddress.Name) == "ssh" {
				held = append(held, fmt.Sprintf("%d: service %s", fd, unixAddress.Name))
			}
		}
		peer, err := unix.Getpeername(fd)
		if upstream, ok := peer.(*unix.SockaddrInet4); err == nil && ok && upstream.Port == int(port) {
			held = append(held, fmt.Sprintf("%d: connection to the server", fd))
		}
		if path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && filepath.Base(strings.TrimSuffix(path, " (deleted)")) == "ssh" {
			held = append(held, fmt.Sprintf("%d: reference to service %s", fd, path))
		}
	}
	return held
}

// agentReferences returns the descriptors that refer to the user's agent socket
// by path, which only Linux opens.
func agentReferences(t *testing.T, socket string) map[int]bool {
	t.Helper()
	held := map[int]bool{}
	for fd := range openDescriptors(t) {
		if path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && path == socket {
			held[fd] = true
		}
	}
	return held
}

// openDescriptors reads names only: looking up an entry fails when another part
// of the host closes that descriptor meanwhile.
func openDescriptors(t *testing.T) map[int]bool {
	t.Helper()
	directory, err := os.Open("/dev/fd")
	testutil.FailErr(t, "open descriptor list", err)
	defer func() { _ = directory.Close() }()
	names, err := directory.Readdirnames(-1)
	testutil.FailErr(t, "read descriptor list", err)
	open := map[int]bool{}
	for _, name := range names {
		if fd, err := strconv.Atoi(name); err == nil {
			open[fd] = true
		}
	}
	return open
}
