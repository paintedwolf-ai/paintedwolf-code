//go:build unix

package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// sshJobHandles names the descriptors of this process that belong to a mediated
// SSH command: its service's sockets and its connections to the server at port.
// Every other part of the host opens and keeps descriptors at its own pace.
func sshJobHandles(port uint16) []string {
	var held []string
	for fd := range openDescriptors() {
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
func agentReferences(socket string) map[int]bool {
	held := map[int]bool{}
	for fd := range openDescriptors() {
		if path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && path == socket {
			held[fd] = true
		}
	}
	return held
}

func openDescriptors() map[int]bool {
	open := map[int]bool{}
	entries, _ := os.ReadDir("/dev/fd")
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil {
			open[fd] = true
		}
	}
	return open
}
