//go:build !darwin

package socketref

import "net"

func newOwnedPeerCheck(func([8]uint32) bool) func(net.Conn) error {
	return func(net.Conn) error {
		return &PeerRefusalError{Reason: PeerRefusalIdentityAbsent, Err: ErrUnsupported}
	}
}
