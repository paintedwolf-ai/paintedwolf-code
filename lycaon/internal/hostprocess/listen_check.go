package hostprocess

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/lineage"
)

// PortInventory reads host listeners and the processes holding them.
type PortInventory interface {
	PortHolders(ctx context.Context, session string, query lineage.ListenerQuery) (PortHolderTable, error)
}

// HolderKind classifies who holds a listening socket without disclosing
// identifying details of processes outside the session.
type HolderKind string

const (
	// HolderNone means no other process was observed on the port.
	HolderNone HolderKind = ""
	// HolderOtherSessionProcess means another process owned by this session holds the port.
	HolderOtherSessionProcess HolderKind = "other_session_process"
	// HolderForeignProcess means a readable process outside this session holds the port.
	HolderForeignProcess HolderKind = "foreign_process"
	// HolderUnreadableProcess means a socket is listening whose holding process could not be read.
	HolderUnreadableProcess HolderKind = "unreadable_process"
)

// ProcessOwnership identifies the launches and direct PIDs belonging to one
// tracked background process handle.
type ProcessOwnership struct {
	Lineages []string
	PIDs     []int
}

// ListenerCheckStatus is the outcome of verifying that a named process owns the
// TCP listener reachable by a loopback URL.
type ListenerCheckStatus string

const (
	// ListenerOwned means the named process (or one of its children) listens on
	// a reachable address and no other process answers there.
	ListenerOwned ListenerCheckStatus = "owned"
	// ListenerConflict means another process answers on an address reachable by the URL.
	ListenerConflict ListenerCheckStatus = "conflict"
	// ListenerNotListening means the named process is not listening on any
	// address reachable by the URL and no other process answers there.
	ListenerNotListening ListenerCheckStatus = "not_listening"
	// ListenerUnreadable means the host could not read who listens; callers
	// should note this and proceed rather than refusing.
	ListenerUnreadable ListenerCheckStatus = "unreadable"
)

// ListenerCheckResult describes the outcome of checking a process_handle against a URL.
type ListenerCheckResult struct {
	Status     ListenerCheckStatus
	Port       uint16
	HolderKind HolderKind
	// OwnedAddresses lists TCP addresses where the named process was observed
	// listening on this port (for example, on the other address family).
	OwnedAddresses []string
	// UnreadableReason is set when Status is ListenerUnreadable or when Status
	// is ListenerOwned but the host withheld some sockets.
	UnreadableReason string
}

// PortConflict reports one requested local_listen port already held by another process.
type PortConflict struct {
	Port       uint16
	HolderKind HolderKind
}

var ipv4Loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// CheckProcessListener verifies that the process identified by ownership (or one
// of its descendants) listens on a TCP address reachable by (host, port) and
// that no other program answers there.
func CheckProcessListener(
	ctx context.Context,
	inv PortInventory,
	sessionID, host string,
	port uint16,
	ownership ProcessOwnership,
) ListenerCheckResult {
	if inv == nil {
		inv = New()
	}
	table, err := inv.PortHolders(ctx, sessionID, lineage.ListenerQuery{
		Protocols: []lineage.Protocol{lineage.ProtocolTCP},
		Port:      port,
	})
	if err != nil {
		return ListenerCheckResult{
			Status:           ListenerUnreadable,
			Port:             port,
			UnreadableReason: "observer_failed",
		}
	}

	var (
		oursCount         int
		otherSessionCount int
		foreignCount      int
		unreadableCount   int
		allOwnedAddresses []string
	)
	for _, holder := range table.Holders {
		if holder.Socket.Protocol != lineage.ProtocolTCP || holder.Socket.Port != int(port) {
			continue
		}
		owned := ownedByProcess(holder.Process, ownership)
		if owned && holder.Socket.Address.IsValid() {
			allOwnedAddresses = append(allOwnedAddresses, formatSocketHost(holder.Socket.Address.Unmap()))
		}
		if !socketMatchesTargetHost(holder.Socket, host) {
			continue
		}
		switch {
		case owned:
			oursCount++
		case holder.Process != nil && holder.Process.Owned:
			otherSessionCount++
		case holder.Process != nil:
			foreignCount++
		default:
			unreadableCount++
		}
	}
	if len(allOwnedAddresses) > 0 {
		slices.Sort(allOwnedAddresses)
		allOwnedAddresses = slices.Compact(allOwnedAddresses)
	}

	if foreignCount > 0 {
		return ListenerCheckResult{
			Status:         ListenerConflict,
			Port:           port,
			HolderKind:     HolderForeignProcess,
			OwnedAddresses: allOwnedAddresses,
		}
	}
	if otherSessionCount > 0 {
		return ListenerCheckResult{
			Status:         ListenerConflict,
			Port:           port,
			HolderKind:     HolderOtherSessionProcess,
			OwnedAddresses: allOwnedAddresses,
		}
	}
	if unreadableCount > 0 {
		if oursCount > 0 || len(allOwnedAddresses) > 0 {
			return ListenerCheckResult{
				Status:         ListenerConflict,
				Port:           port,
				HolderKind:     HolderUnreadableProcess,
				OwnedAddresses: allOwnedAddresses,
			}
		}
		return ListenerCheckResult{
			Status:           ListenerUnreadable,
			Port:             port,
			UnreadableReason: "holder_unreadable",
		}
	}
	if oursCount > 0 {
		res := ListenerCheckResult{
			Status:         ListenerOwned,
			Port:           port,
			OwnedAddresses: allOwnedAddresses,
		}
		if !table.Complete {
			res.UnreadableReason = "table_incomplete"
		}
		return res
	}
	// Even when the host-wide table withholds other users' sockets,
	// reconcileListeners walks this user's own processes, so absence of any
	// owned or unreadable listener still proves the named process does not
	// listen on a reachable address.
	return ListenerCheckResult{
		Status:         ListenerNotListening,
		Port:           port,
		OwnedAddresses: allOwnedAddresses,
	}
}

// CheckLocalListenPorts reports which of ports already have a TCP listener
// before a local_listen call starts. An unreadable listener table returns nil.
func CheckLocalListenPorts(
	ctx context.Context,
	inv PortInventory,
	sessionID string,
	ports []uint16,
) []PortConflict {
	if len(ports) == 0 {
		return nil
	}
	if inv == nil {
		inv = New()
	}
	wanted := slices.Clone(ports)
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)

	query := lineage.ListenerQuery{Protocols: []lineage.Protocol{lineage.ProtocolTCP}}
	if len(wanted) == 1 {
		query.Port = wanted[0]
	}
	table, err := inv.PortHolders(ctx, sessionID, query)
	if err != nil {
		return nil
	}

	byPort := make(map[uint16]HolderKind, len(wanted))
	for _, holder := range table.Holders {
		if holder.Socket.Protocol != lineage.ProtocolTCP || holder.Socket.Port <= 0 || holder.Socket.Port > 65535 {
			continue
		}
		p := uint16(holder.Socket.Port)
		if !slices.Contains(wanted, p) {
			continue
		}
		var kind HolderKind
		switch {
		case holder.Process != nil && !holder.Process.Owned:
			kind = HolderForeignProcess
		case holder.Process != nil && holder.Process.Owned:
			kind = HolderOtherSessionProcess
		default:
			kind = HolderUnreadableProcess
		}
		if holderPriority(kind) > holderPriority(byPort[p]) {
			byPort[p] = kind
		}
	}

	var conflicts []PortConflict
	for _, p := range wanted {
		if kind := byPort[p]; kind != HolderNone {
			conflicts = append(conflicts, PortConflict{Port: p, HolderKind: kind})
		}
	}
	return conflicts
}

func holderPriority(kind HolderKind) int {
	switch kind {
	case HolderForeignProcess:
		return 3
	case HolderOtherSessionProcess:
		return 2
	case HolderUnreadableProcess:
		return 1
	default:
		return 0
	}
}

func ownedByProcess(proc *CapturedProcess, ownership ProcessOwnership) bool {
	if proc == nil {
		return false
	}
	if proc.Owned && proc.Launch != "" && slices.Contains(ownership.Lineages, string(proc.Launch)) {
		return true
	}
	return proc.PID > 0 && slices.Contains(ownership.PIDs, proc.PID)
}

func socketMatchesTargetHost(sock ListeningSocket, host string) bool {
	sockAddr := sock.Address.Unmap()
	if !sockAddr.IsValid() {
		return false
	}
	folded := strings.TrimSpace(host)
	if len(folded) > 1 && strings.HasPrefix(folded, "[") && strings.HasSuffix(folded, "]") {
		folded = folded[1 : len(folded)-1]
	}
	folded = strings.TrimRight(strings.ToLower(folded), ".")
	if target, err := netip.ParseAddr(folded); err == nil {
		target = target.Unmap()
		if target.Is4() {
			if sockAddr.Is4() {
				return sockAddr == target || sockAddr.IsUnspecified() || (target.IsUnspecified() && sockAddr.IsLoopback())
			}
			return sockAddr.Is6() && sockAddr.IsUnspecified() && !sock.IPv6Only
		}
		if target.Is6() {
			return sockAddr.Is6() && (sockAddr == target || sockAddr.IsUnspecified() || (target.IsUnspecified() && sockAddr.IsLoopback()))
		}
		return false
	}
	// Hostnames such as localhost or *.localhost can resolve to either IPv4 or IPv6 loopback.
	return sockAddr == ipv4Loopback || sockAddr == netip.IPv6Loopback() || sockAddr.IsUnspecified()
}

func formatSocketHost(addr netip.Addr) string {
	if addr.Is6() {
		return "[" + addr.String() + "]"
	}
	return addr.String()
}
