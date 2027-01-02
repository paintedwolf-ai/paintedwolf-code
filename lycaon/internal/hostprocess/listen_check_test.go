package hostprocess_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
)

type stubPortInventory struct {
	table hostprocess.PortHolderTable
	err   error
}

func (s stubPortInventory) PortHolders(context.Context, string, lineage.ListenerQuery) (hostprocess.PortHolderTable, error) {
	return s.table, s.err
}

func tcpHolder(addr string, port int, ipv6Only bool, proc *hostprocess.CapturedProcess) hostprocess.PortHolder {
	return hostprocess.PortHolder{
		Socket: hostprocess.ListeningSocket{
			Protocol: lineage.ProtocolTCP,
			Address:  netip.MustParseAddr(addr),
			Port:     port,
			IPv6Only: ipv6Only,
		},
		Process: proc,
	}
}

func ownedProc(pid int, launch lineage.ID) *hostprocess.CapturedProcess {
	return &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: pid, Owned: true},
		Launch:  launch,
	}
}

func foreignProc(pid int) *hostprocess.CapturedProcess {
	return &hostprocess.CapturedProcess{
		Process: hostprocess.Process{PID: pid, Owned: false},
	}
}

func TestCheckProcessListener_AddressFamiliesAndHolders(t *testing.T) {
	own := hostprocess.ProcessOwnership{Lineages: []string{"lin-ours"}}
	ours := ownedProc(101, "lin-ours")
	child := ownedProc(102, "lin-ours")
	otherSess := ownedProc(201, "lin-other")
	foreign := foreignProc(301)

	cases := []struct {
		name           string
		host           string
		port           uint16
		inv            stubPortInventory
		wantStatus     hostprocess.ListenerCheckStatus
		wantHolderKind hostprocess.HolderKind
		wantOwnedAddrs []string
		wantUnreadable string
	}{
		{
			name: "held only by ours on ipv4",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("127.0.0.1", 8090, false, ours)}}},
			wantStatus: hostprocess.ListenerOwned, wantOwnedAddrs: []string{"127.0.0.1"},
		},
		{
			name: "held by child of our lineage on localhost",
			host: "localhost", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("::1", 8090, true, child)}}},
			wantStatus: hostprocess.ListenerOwned, wantOwnedAddrs: []string{"[::1]"},
		},
		{
			name: "dual-stack wildcard ours answers ipv4",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("::", 8090, false, ours)}}},
			wantStatus: hostprocess.ListenerOwned, wantOwnedAddrs: []string{"[::]"},
		},
		{
			name: "ipv6-only wildcard ours does not answer ipv4",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("::", 8090, true, ours)}}},
			wantStatus: hostprocess.ListenerNotListening, wantOwnedAddrs: []string{"[::]"},
		},
		{
			name: "foreign on ipv4 ours on ipv6 conflicts for localhost",
			host: "localhost", port: 8090,
			inv: stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, foreign),
				tcpHolder("::1", 8090, true, ours),
			}}},
			wantStatus: hostprocess.ListenerConflict, wantHolderKind: hostprocess.HolderForeignProcess, wantOwnedAddrs: []string{"[::1]"},
		},
		{
			name: "foreign on ipv4 ours on ipv6 conflicts for 127.0.0.1",
			host: "127.0.0.1", port: 8090,
			inv: stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, foreign),
				tcpHolder("::1", 8090, true, ours),
			}}},
			wantStatus: hostprocess.ListenerConflict, wantHolderKind: hostprocess.HolderForeignProcess, wantOwnedAddrs: []string{"[::1]"},
		},
		{
			name: "foreign on ipv4 ours on ipv6 allows explicit ipv6 target",
			host: "::1", port: 8090,
			inv: stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, foreign),
				tcpHolder("::1", 8090, true, ours),
			}}},
			wantStatus: hostprocess.ListenerOwned, wantOwnedAddrs: []string{"[::1]"},
		},
		{
			name: "foreign on ipv6 ours on ipv4 conflicts for localhost",
			host: "localhost", port: 8090,
			inv: stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, ours),
				tcpHolder("::1", 8090, true, foreign),
			}}},
			wantStatus: hostprocess.ListenerConflict, wantHolderKind: hostprocess.HolderForeignProcess, wantOwnedAddrs: []string{"127.0.0.1"},
		},
		{
			name: "other session process conflicts",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("127.0.0.1", 8090, false, otherSess)}}},
			wantStatus: hostprocess.ListenerConflict, wantHolderKind: hostprocess.HolderOtherSessionProcess,
		},
		{
			name: "unreadable holder beside ours on other family conflicts",
			host: "localhost", port: 8090,
			inv: stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, nil),
				tcpHolder("::1", 8090, true, ours),
			}}},
			wantStatus: hostprocess.ListenerConflict, wantHolderKind: hostprocess.HolderUnreadableProcess, wantOwnedAddrs: []string{"[::1]"},
		},
		{
			name: "unreadable holder alone does not refuse",
			host: "127.0.0.1", port: 8090,
			inv:            stubPortInventory{table: hostprocess.PortHolderTable{Complete: true, Holders: []hostprocess.PortHolder{tcpHolder("127.0.0.1", 8090, false, nil)}}},
			wantStatus:     hostprocess.ListenerUnreadable,
			wantUnreadable: "holder_unreadable",
		},
		{
			name: "observer error does not refuse",
			host: "127.0.0.1", port: 8090,
			inv:            stubPortInventory{err: errors.New("unreadable")},
			wantStatus:     hostprocess.ListenerUnreadable,
			wantUnreadable: "observer_failed",
		},
		{
			name: "incomplete table with no listeners still reports not listening",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: false}},
			wantStatus: hostprocess.ListenerNotListening,
		},
		{
			name: "incomplete table with ours proceeds with notice",
			host: "127.0.0.1", port: 8090,
			inv:            stubPortInventory{table: hostprocess.PortHolderTable{Complete: false, Holders: []hostprocess.PortHolder{tcpHolder("127.0.0.1", 8090, false, ours)}}},
			wantStatus:     hostprocess.ListenerOwned,
			wantOwnedAddrs: []string{"127.0.0.1"},
			wantUnreadable: "table_incomplete",
		},
		{
			name: "complete empty table reports not listening",
			host: "127.0.0.1", port: 8090,
			inv:        stubPortInventory{table: hostprocess.PortHolderTable{Complete: true}},
			wantStatus: hostprocess.ListenerNotListening,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, ok := egress.ParseLocalTargetAddr(tc.host)
			if !ok {
				t.Fatalf("ParseLocalTargetAddr(%q) = false", tc.host)
			}
			got := hostprocess.CheckProcessListener(t.Context(), tc.inv, "sess", target, tc.port, own)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q (%+v)", got.Status, tc.wantStatus, got)
			}
			if got.HolderKind != tc.wantHolderKind {
				t.Fatalf("holder_kind = %q, want %q", got.HolderKind, tc.wantHolderKind)
			}
			if !slices.Equal(got.OwnedAddresses, tc.wantOwnedAddrs) {
				t.Fatalf("owned_addresses = %v, want %v", got.OwnedAddresses, tc.wantOwnedAddrs)
			}
			if got.UnreadableReason != tc.wantUnreadable {
				t.Fatalf("unreadable_reason = %q, want %q", got.UnreadableReason, tc.wantUnreadable)
			}
		})
	}
}

func TestCheckLocalListenPorts(t *testing.T) {
	inv := stubPortInventory{
		table: hostprocess.PortHolderTable{
			Complete: true,
			Holders: []hostprocess.PortHolder{
				tcpHolder("127.0.0.1", 8090, false, foreignProc(301)),
				tcpHolder("::1", 8091, true, ownedProc(201, "lin-other")),
				tcpHolder("127.0.0.1", 8092, false, nil),
			},
		},
	}
	got := hostprocess.CheckLocalListenPorts(t.Context(), inv, "sess", []uint16{8093, 8091, 8090, 8092, 8090})
	want := []hostprocess.PortConflict{
		{Port: 8090, HolderKind: hostprocess.HolderForeignProcess},
		{Port: 8091, HolderKind: hostprocess.HolderOtherSessionProcess},
		{Port: 8092, HolderKind: hostprocess.HolderUnreadableProcess},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("conflicts = %+v, want %+v", got, want)
	}
	if gotErr := hostprocess.CheckLocalListenPorts(t.Context(), stubPortInventory{err: errors.New("boom")}, "sess", []uint16{8090}); len(gotErr) != 0 {
		t.Fatalf("observer error should return no conflicts, got %+v", gotErr)
	}
}
