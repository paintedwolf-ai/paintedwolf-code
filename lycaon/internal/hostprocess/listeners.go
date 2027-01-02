package hostprocess

import (
	"context"
	"net/netip"
	"slices"

	"github.com/lycaon/lycaon/internal/lineage"
)

// ListeningSocket is a listening TCP socket or bound, unconnected UDP socket
// and the user the kernel records as its owner.
type ListeningSocket struct {
	Protocol lineage.Protocol `json:"protocol"`
	Address  netip.Addr       `json:"address"`
	Port     int              `json:"port"`
	UID      uint32           `json:"uid"`
	IPv6Only bool             `json:"ipv6_only,omitempty"`
}

// PortHolder pairs a listening socket with one process holding it. Process is
// nil when the holder could not be read: the port is held, the PID unknown.
// SocketHandle identifies the underlying kernel socket when known so callers
// can distinguish multiple processes sharing one socket from distinct sockets
// bound to the same address.
type PortHolder struct {
	Socket       ListeningSocket
	Process      *CapturedProcess
	SocketHandle uint64
}

// PortHolderTable is one read of the queried port holders. Complete is false
// when the host withheld sockets, so a port with no row may still be held.
type PortHolderTable struct {
	Holders  []PortHolder
	Complete bool
}

// PortHolders reads the queried host listeners and the processes holding them.
// Callers decide what the caller's approval lets them show.
func (s *Service) PortHolders(ctx context.Context, session string, query lineage.ListenerQuery) (PortHolderTable, error) {
	table, err := s.listeners(query)
	if err != nil {
		return PortHolderTable{}, err
	}
	var pids []int
	for _, listener := range table.Listeners {
		for _, holder := range listener.Holders {
			pids = append(pids, holder.PID)
		}
	}
	slices.Sort(pids)
	seen, err := s.attribute(ctx, session, slices.Compact(pids))
	if err != nil {
		return PortHolderTable{}, err
	}
	return PortHolderTable{Holders: seen.holders(table), Complete: table.Complete}, nil
}
