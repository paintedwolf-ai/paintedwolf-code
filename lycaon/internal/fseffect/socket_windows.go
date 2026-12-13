//go:build windows

package fseffect

import (
	"context"
	"errors"
	"net"
)

// ErrUnixSocketOwnershipUnsupported reports that held-parent atomic Unix socket
// ownership is unavailable on Windows. TCP loopback listeners remain supported.
var ErrUnixSocketOwnershipUnsupported = errors.New("held-parent atomic unix socket ownership is unavailable on windows")

// SocketBindHooks mirrors the Unix bind hook struct for cross-platform compilation.
type SocketBindHooks struct {
	BeforeBind    func()
	BeforePublish func()
}

// HeldSocketParent is unavailable on Windows because held-parent atomic socket
// publication and identity-verified quarantine removal require Unix directory fds.
type HeldSocketParent struct{}

// OpenSocketParent explicitly refuses Unix domain socket listeners on Windows.
func OpenSocketParent(_ string) (*HeldSocketParent, error) {
	return nil, ErrUnixSocketOwnershipUnsupported
}

// ListenUnix explicitly refuses Unix domain socket listeners on Windows.
func (*HeldSocketParent) ListenUnix(_ context.Context, _ ...SocketBindHooks) (net.Listener, error) {
	return nil, ErrUnixSocketOwnershipUnsupported
}

// RemoveOwned is a no-op on Windows where OpenSocketParent always refuses.
func (*HeldSocketParent) RemoveOwned() error { return nil }

// Close is a no-op on Windows where OpenSocketParent always refuses.
func (*HeldSocketParent) Close() error { return nil }
