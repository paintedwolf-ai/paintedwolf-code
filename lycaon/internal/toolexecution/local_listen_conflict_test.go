package toolexecution

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPortInventory struct {
	table hostprocess.PortHolderTable
	err   error
}

func (s stubPortInventory) PortHolders(context.Context, string, lineage.ListenerQuery) (hostprocess.PortHolderTable, error) {
	return s.table, s.err
}

func TestNoteLocalListenConflicts_LiveForeignListener(t *testing.T) {
	// Real foreign TCP listener held by this test process (outside session "sess-live").
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	testutil.FailErr(t, "listen foreign tcp", err)
	t.Cleanup(func() { _ = ln.Close() })
	port := uint16(ln.Addr().(*net.TCPAddr).Port)

	caps := &Capabilities{}
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-live"},
		Effects:  tools.InvocationEffects{Out: out},
	}
	caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{port}}, nil)

	if !out.Facts.HasCode(policycode.LocalListenPortConflict) {
		t.Fatalf("expected %s feedback for live foreign listener on port %d, got %+v", policycode.LocalListenPortConflict, port, out.Facts.Codes)
	}
	fb := out.Facts.FeedbackFor(policycode.LocalListenPortConflict)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hint config", err)
	enricher := guidance.NewToolOutputEnricher(hints, nil, nil)
	enriched := enricher.Enrich(t.Context(), guidance.EnrichInput{
		SessionID: "sess-live",
		Session:   &api.Session{ID: "sess-live"},
		Tool:      "command",
		Output:    `{"state":"running"}`,
		Facts:     out.Facts,
	})
	portStr := strconv.Itoa(int(port))
	if !strings.Contains(enriched.Facts.HostNote, portStr) || !strings.Contains(enriched.Facts.HostNote, "outside this session") {
		t.Fatalf("banner did not report port %s and holder kind: %q (details=%+v)", portStr, enriched.Facts.HostNote, fb.Details)
	}
}

func TestNoteLocalListenConflicts_FreePortAndHolderKinds(t *testing.T) {
	t.Run("free port emits no notice", func(t *testing.T) {
		caps := &Capabilities{}
		caps.SetPortInventory(stubPortInventory{table: hostprocess.PortHolderTable{Complete: true}})
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{8090}}, nil)
		if out.Facts.HasCode(policycode.LocalListenPortConflict) {
			t.Fatalf("unexpected conflict feedback on free port: %+v", out.Facts.Codes)
		}
	})

	t.Run("other session and unreadable holders render cleanly", func(t *testing.T) {
		caps := &Capabilities{}
		caps.SetPortInventory(stubPortInventory{table: hostprocess.PortHolderTable{
			Complete: true,
			Holders: []hostprocess.PortHolder{
				{
					Socket:  hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("127.0.0.1"), Port: 8091},
					Process: &hostprocess.CapturedProcess{Process: hostprocess.Process{PID: 101, Owned: true}},
				},
				{
					Socket: hostprocess.ListeningSocket{Protocol: lineage.ProtocolTCP, Address: netip.MustParseAddr("::1"), Port: 8092, IPv6Only: true},
				},
			},
		}})
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		caps.noteLocalListenConflicts(t.Context(), &tc, &tools.LocalListenResult{Authorized: true, Ports: []uint16{8091, 8092}}, nil)
		if !out.Facts.HasCode(policycode.LocalListenPortConflict) {
			t.Fatalf("expected %s feedback, got %+v", policycode.LocalListenPortConflict, out.Facts.Codes)
		}
		hints, err := guidance.LoadHintConfigStock()
		testutil.FailErr(t, "load stock hint config", err)
		enricher := guidance.NewToolOutputEnricher(hints, nil, nil)
		enriched := enricher.Enrich(t.Context(), guidance.EnrichInput{
			SessionID: "sess",
			Session:   &api.Session{ID: "sess"},
			Tool:      "terminal_open",
			Output:    `{"id":"term-1"}`,
			Facts:     out.Facts,
		})
		for _, want := range []string{"8091", "another process in this session", "8092", "holder could not be read"} {
			if !strings.Contains(enriched.Facts.HostNote, want) {
				t.Fatalf("banner missing %q:\n%s", want, enriched.Facts.HostNote)
			}
		}
	})
}
