//go:build darwin && cgo

package lineage

/*
#include "socket_darwin.h"
*/
import "C"

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"os"
	"syscall"
	"unsafe"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// SocketsOf reads native TCP identities, never a tool's stdout or requested ports.
// An inaccessible or concurrently reused process returns a typed OS failure.
func SocketsOf(pid int) ([]SocketObservation, error) {
	sockets, err := observeSockets(pid)
	if err != nil {
		return nil, err
	}
	return tcpOnly(sockets), nil
}

// observeSockets reads every TCP and UDP socket one current incarnation holds.
func observeSockets(pid int) ([]SocketObservation, error) {
	holder, err := processIdentity(pid)
	if err != nil {
		return nil, err
	}
	var rows *C.struct_pw_socket_row
	var count C.int
	if code := C.pw_socket_rows(C.int(pid), &rows, &count); code != 0 {
		if osprocess.Ended(pid) {
			return nil, os.ErrProcessDone
		}
		return nil, syscall.Errno(code)
	}
	defer C.free(unsafe.Pointer(rows))
	current, err := processIdentity(pid)
	if err != nil {
		return nil, err
	}
	if current != holder {
		return nil, os.ErrProcessDone
	}
	result := make([]SocketObservation, 0, int(count))
	for _, row := range unsafe.Slice(rows, int(count)) {
		var local, remote netip.Addr
		if row.ipv4 != 0 {
			var a, b [4]byte
			copy(a[:], unsafe.Slice((*byte)(unsafe.Pointer(&row.local[0])), 4))
			copy(b[:], unsafe.Slice((*byte)(unsafe.Pointer(&row.remote[0])), 4))
			local, remote = netip.AddrFrom4(a), netip.AddrFrom4(b)
		} else {
			var a, b [16]byte
			copy(a[:], unsafe.Slice((*byte)(unsafe.Pointer(&row.local[0])), 16))
			copy(b[:], unsafe.Slice((*byte)(unsafe.Pointer(&row.remote[0])), 16))
			local, remote = netip.AddrFrom16(a), netip.AddrFrom16(b)
		}
		protocol := ProtocolTCP
		if row.udp != 0 {
			protocol = ProtocolUDP
		}
		// Keep opaque kernel pointers out of logs and later receipt projections.
		identity := sha256.Sum256([]byte(fmt.Sprintf("darwin-%s:%d:%d:%d", protocol, row.socket_handle, row.pcb_handle, row.generation)))
		result = append(result, SocketObservation{
			sharedBind: row.shared_bind != 0,
			Protocol:   protocol, Local: netip.AddrPortFrom(local, uint16(row.local_port)), Remote: netip.AddrPortFrom(remote, uint16(row.remote_port)),
			ResourceID: fmt.Sprintf("%s:%x", protocol, identity), Listening: row.listening != 0, IPv6Only: row.ipv6_only != 0, Holder: holder, handle: uint64(row.socket_handle), uid: uint32(row.uid),
		})
	}
	return result, nil
}

// tcpOnly keeps the TCP observations; loopback admission and lineage socket
// ownership never consider UDP.
func tcpOnly(sockets []SocketObservation) []SocketObservation {
	out := sockets[:0]
	for _, socket := range sockets {
		if socket.Protocol == ProtocolTCP {
			out = append(out, socket)
		}
	}
	return out
}
