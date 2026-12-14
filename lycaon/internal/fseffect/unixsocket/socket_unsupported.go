//go:build !linux

package unixsocket

import (
	"context"
	"errors"
	"net"
)

// ErrUnixSocketOwnershipUnsupported reports that kernel-resolved held-directory
// Unix socket binding (such as Linux /proc/self/fd/<fd>/<name>) is unavailable
// on this platform. TCP loopback listeners remain supported independently.
var ErrUnixSocketOwnershipUnsupported = errors.New("held-parent atomic unix socket ownership requires Linux /proc/self/fd bind support")

// SocketBindHooks mirrors the Linux bind hook struct for cross-platform compilation.
type SocketBindHooks struct {
	BeforeBind    func()
	BeforeProof   func(stageFD int, entryName string)
	BeforePublish func()
}

// HeldSocketParent is unavailable on non-Linux platforms where binding a Unix
// socket cannot resolve directly through a pinned parent directory descriptor.
type HeldSocketParent struct{}

// OpenSocketParent explicitly refuses Unix domain socket listeners on non-Linux hosts.
func OpenSocketParent(_ string) (*HeldSocketParent, error) {
	return nil, ErrUnixSocketOwnershipUnsupported
}

// ListenUnix explicitly refuses Unix domain socket listeners on non-Linux hosts.
func (*HeldSocketParent) ListenUnix(_ context.Context, _ ...SocketBindHooks) (net.Listener, error) {
	return nil, ErrUnixSocketOwnershipUnsupported
}

// RemoveOwned is a no-op where OpenSocketParent always refuses.
func (*HeldSocketParent) RemoveOwned() error { return nil }

// Close is a no-op where OpenSocketParent always refuses.
func (*HeldSocketParent) Close() error { return nil }
