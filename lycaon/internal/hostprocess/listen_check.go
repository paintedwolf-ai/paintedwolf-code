package hostprocess

import (
	"context"
	"net/netip"
	"slices"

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
	// OwnedAddresses lists TCP bind addresses where the named process was
	// observed listening on this port.
	OwnedAddresses []string
	// AnswerAddresses lists literal loopback addresses (such as 127.0.0.1 or
	// [::1]) on this port where the named process is the sole most-exact
	// listener and therefore answers connections unambiguously.
	AnswerAddresses []string
	// UnreadableReason is set when Status is ListenerUnreadable or when Status
	// is ListenerOwned but the host withheld some sockets or an unreadable
	// listener was shadowed by ours.
	UnreadableReason string
}

// PortConflict reports one requested local_listen port already held by another process.
type PortConflict struct {
	Port       uint16
	HolderKind HolderKind
}

var ipv4Loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// CheckProcessListener verifies that the process identified by ownership (or one
// of its descendants) is the listener reached by (target, port) and that no
// other program answers there. An invalid target denotes a loopback hostname
// (localhost) that may resolve to either IPv4 or IPv6 loopback.
//
// Each concrete address the target can stand for is judged independently using
// kernel socket-specificity precedence: exact address > unspecified of the same
// family > dual-stack [::] (for IPv4 targets). Only the most exact listeners at
// an address count; two equally exact sockets of different holders conflict. A
// single kernel socket held by multiple processes is ours when one of ours is
// among its holders.
func CheckProcessListener(
	ctx context.Context,
	inv PortInventory,
	sessionID string,
	target netip.Addr,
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

	sockets, allOwnedAddresses := groupPortHolders(table.Holders, port, ownership)
	answerAddrs := answerableLoopbackAddresses(sockets, target)

	var (
		conflictKind    HolderKind
		unreadableAtHit bool
		oursWonAny      bool
		lowerUnreadable bool
	)
	for _, addr := range targetAddresses(target) {
		out := evaluateAddress(sockets, addr)
		switch out.state {
		case addrConflict:
			if holderPriority(out.holderKind) > holderPriority(conflictKind) {
				conflictKind = out.holderKind
			}
		case addrUnreadable:
			unreadableAtHit = true
		case addrOurs:
			oursWonAny = true
			if out.hasLowerUnreadable {
				lowerUnreadable = true
			}
		}
	}

	if conflictKind != HolderNone {
		return ListenerCheckResult{
			Status:          ListenerConflict,
			Port:            port,
			HolderKind:      conflictKind,
			OwnedAddresses:  allOwnedAddresses,
			AnswerAddresses: answerAddrs,
		}
	}
	if unreadableAtHit {
		if len(allOwnedAddresses) > 0 {
			return ListenerCheckResult{
				Status:          ListenerConflict,
				Port:            port,
				HolderKind:      HolderUnreadableProcess,
				OwnedAddresses:  allOwnedAddresses,
				AnswerAddresses: answerAddrs,
			}
		}
		return ListenerCheckResult{
			Status:           ListenerUnreadable,
			Port:             port,
			UnreadableReason: "holder_unreadable",
		}
	}
	if oursWonAny {
		res := ListenerCheckResult{
			Status:          ListenerOwned,
			Port:            port,
			OwnedAddresses:  allOwnedAddresses,
			AnswerAddresses: answerAddrs,
		}
		if lowerUnreadable {
			res.UnreadableReason = "holder_unreadable"
		} else if !table.Complete {
			res.UnreadableReason = "table_incomplete"
		}
		return res
	}
	// Even when the host-wide table withholds other users' sockets,
	// reconcileListeners walks this user's own processes, so absence of any
	// owned or unreadable listener still proves the named process does not
	// listen on a reachable address.
	return ListenerCheckResult{
		Status:          ListenerNotListening,
		Port:            port,
		OwnedAddresses:  allOwnedAddresses,
		AnswerAddresses: answerAddrs,
	}
}

type groupedSocket struct {
	socket     ListeningSocket
	isOurs     bool
	holderKind HolderKind
}

func groupPortHolders(holders []PortHolder, port uint16, ownership ProcessOwnership) ([]groupedSocket, []string) {
	byHandle := make(map[uint64]int, len(holders))
	var sockets []groupedSocket
	for _, holder := range holders {
		if holder.Socket.Protocol != lineage.ProtocolTCP || holder.Socket.Port != int(port) {
			continue
		}
		idx := -1
		if holder.SocketHandle != 0 {
			if existing, ok := byHandle[holder.SocketHandle]; ok {
				idx = existing
			}
		}
		if idx < 0 {
			idx = len(sockets)
			sockets = append(sockets, groupedSocket{socket: holder.Socket})
			if holder.SocketHandle != 0 {
				byHandle[holder.SocketHandle] = idx
			}
		}
		g := &sockets[idx]
		if ownedByProcess(holder.Process, ownership) {
			g.isOurs = true
			continue
		}
		var kind HolderKind
		switch {
		case holder.Process != nil && holder.Process.Owned:
			kind = HolderOtherSessionProcess
		case holder.Process != nil:
			kind = HolderForeignProcess
		default:
			kind = HolderUnreadableProcess
		}
		if holderPriority(kind) > holderPriority(g.holderKind) {
			g.holderKind = kind
		}
	}

	var allOwnedAddresses []string
	for _, g := range sockets {
		if g.isOurs && g.socket.Address.IsValid() {
			allOwnedAddresses = append(allOwnedAddresses, formatSocketHost(g.socket.Address.Unmap()))
		}
	}
	if len(allOwnedAddresses) > 0 {
		slices.Sort(allOwnedAddresses)
		allOwnedAddresses = slices.Compact(allOwnedAddresses)
	}
	return sockets, allOwnedAddresses
}

type addrState int

const (
	addrNone addrState = iota
	addrOurs
	addrUnreadable
	addrConflict
)

type addrOutcome struct {
	state              addrState
	holderKind         HolderKind
	hasLowerUnreadable bool
}

func evaluateAddress(sockets []groupedSocket, addr netip.Addr) addrOutcome {
	bestSpec := 0
	anyUnreadableMatched := false
	for _, g := range sockets {
		spec := socketSpecificity(g.socket, addr)
		if spec == 0 {
			continue
		}
		if !g.isOurs && g.holderKind == HolderUnreadableProcess {
			anyUnreadableMatched = true
		}
		if spec > bestSpec {
			bestSpec = spec
		}
	}
	if bestSpec == 0 {
		return addrOutcome{state: addrNone}
	}

	var (
		oursCount       int
		conflictKind    HolderKind
		unreadableCount int
	)
	for _, g := range sockets {
		if socketSpecificity(g.socket, addr) != bestSpec {
			continue
		}
		if g.isOurs {
			oursCount++
			continue
		}
		switch g.holderKind {
		case HolderForeignProcess, HolderOtherSessionProcess:
			if holderPriority(g.holderKind) > holderPriority(conflictKind) {
				conflictKind = g.holderKind
			}
		default:
			unreadableCount++
		}
	}
	if conflictKind != HolderNone {
		return addrOutcome{state: addrConflict, holderKind: conflictKind}
	}
	if unreadableCount > 0 {
		return addrOutcome{state: addrUnreadable}
	}
	if oursCount > 0 {
		return addrOutcome{state: addrOurs, hasLowerUnreadable: anyUnreadableMatched}
	}
	return addrOutcome{state: addrNone}
}

func targetAddresses(target netip.Addr) []netip.Addr {
	if !target.IsValid() {
		return []netip.Addr{ipv4Loopback, netip.IPv6Loopback()}
	}
	unmapped := target.Unmap()
	if unmapped.Is4() && unmapped.IsUnspecified() {
		return []netip.Addr{ipv4Loopback}
	}
	if unmapped.Is6() && unmapped.IsUnspecified() {
		return []netip.Addr{netip.IPv6Loopback()}
	}
	return []netip.Addr{unmapped}
}

func answerableLoopbackAddresses(sockets []groupedSocket, target netip.Addr) []string {
	candidates := []netip.Addr{ipv4Loopback, netip.IPv6Loopback()}
	if target.IsValid() {
		u := target.Unmap()
		if !u.IsUnspecified() && !slices.Contains(candidates, u) {
			candidates = append(candidates, u)
		}
	}
	var out []string
	for _, addr := range candidates {
		if evaluateAddress(sockets, addr).state == addrOurs {
			out = append(out, formatSocketHost(addr))
		}
	}
	return out
}

// socketSpecificity ranks how specifically sock matches a concrete target
// address addr, following Linux and macOS kernel TCP routing precedence:
// 3 = exact address match, 2 = same-family unspecified wildcard, 1 = dual-stack
// IPv6 wildcard matching an IPv4 target, 0 = does not match.
func socketSpecificity(sock ListeningSocket, addr netip.Addr) int {
	sockAddr := sock.Address.Unmap()
	if !sockAddr.IsValid() || !addr.IsValid() {
		return 0
	}
	if addr.Is4() {
		if sockAddr.Is4() {
			if sockAddr == addr {
				return 3
			}
			if sockAddr.IsUnspecified() {
				return 2
			}
			return 0
		}
		if sockAddr.Is6() && sockAddr.IsUnspecified() && !sock.IPv6Only {
			return 1
		}
		return 0
	}
	if addr.Is6() && sockAddr.Is6() {
		if sockAddr == addr {
			return 3
		}
		if sockAddr.IsUnspecified() {
			return 2
		}
	}
	return 0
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

func formatSocketHost(addr netip.Addr) string {
	if addr.Is6() {
		return "[" + addr.String() + "]"
	}
	return addr.String()
}
