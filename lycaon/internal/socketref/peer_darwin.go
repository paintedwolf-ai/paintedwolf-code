//go:build darwin

package socketref

import (
	"fmt"
	"net"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The retained socket is authority before review. Its first approved connection
// pins the observed process; a later peer change cannot inherit that approval.
func newPeerBinding() func(net.Conn) error {
	var mu sync.Mutex
	var expected [8]uint32
	return func(conn net.Conn) error {
		token, err := readPeerAuditToken(conn)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if expected == ([8]uint32{}) {
			expected = token
		}
		if token != expected {
			return &PeerRefusalError{
				Reason: PeerRefusalChanged,
				Err:    fmt.Errorf("local service process changed"),
			}
		}
		return nil
	}
}

// CaptureOwned retains a destination on macOS and verifies the listener's
// audit token on every connection instead of pinning the first observed peer.
func CaptureOwned(path string, allowPeer func([8]uint32) bool, onRefusal func(*PeerRefusalError)) (*Lease, error) {
	ref, err := Open(path)
	if err != nil {
		return nil, err
	}
	ref.verify = newOwnedPeerCheck(allowPeer)
	ref.verifyPerConnection = true
	ref.onPeerRefusal = onRefusal
	return registerReference(ref), nil
}

// newOwnedPeerCheck verifies the listener's audit token on every connection
// against the requesting chat's live launch marks.
func newOwnedPeerCheck(allow func([8]uint32) bool) func(net.Conn) error {
	return func(conn net.Conn) error {
		token, err := readPeerAuditToken(conn)
		if err != nil {
			return &PeerRefusalError{
				Reason: PeerRefusalIdentityAbsent,
				Err:    err,
			}
		}
		if allow == nil || !allow(token) {
			return &PeerRefusalError{
				Reason: PeerRefusalNotOwned,
			}
		}
		return nil
	}
}

func readPeerAuditToken(conn net.Conn) ([8]uint32, error) {
	var zero [8]uint32
	local, ok := conn.(*net.UnixConn)
	if !ok {
		return zero, ErrUnbound
	}
	raw, err := local.SyscallConn()
	if err != nil {
		return zero, err
	}
	var token [8]uint32
	size := uint32(unsafe.Sizeof(token))
	var code unix.Errno
	if err := raw.Control(func(fd uintptr) {
		_, _, code = unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_LOCAL, unix.LOCAL_PEERTOKEN, uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&size)), 0)
	}); err != nil {
		return zero, err
	}
	if code != 0 {
		return zero, code
	}
	if size != uint32(unsafe.Sizeof(token)) || token[5] == 0 || token[7] == 0 {
		return zero, ErrUnbound
	}
	return token, nil
}
