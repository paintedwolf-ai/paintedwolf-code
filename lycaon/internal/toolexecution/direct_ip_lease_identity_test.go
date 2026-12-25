package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

func directIPLeaseFor(t *testing.T, args map[string]any, declared []string) hitl.DirectIPLease {
	t.Helper()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1",
			SessionID: "chat-a"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-1", Path: "/tmp/proj", IsPrimary: true}},
			ActiveRootID: "root-1"},
	}
	_, lease := DirectIPReview(t.Context(), "command", args, tctx, declared, nil)
	return lease
}

// The direct-network card re-asks only when the command, its declared
// destinations, or the confinement changes; terminal capture and deadlines are neutral.
func TestDirectIPLeaseIdentitySurvivesNeutralArgs(t *testing.T) {
	t.Parallel()
	declared := []string{"https://open.er-api.com:443", "https://api.frankfurter.dev:443"}
	capReq := func(dests []string) map[string]any {
		list := make([]any, 0, len(dests))
		for _, d := range dests {
			list = append(list, d)
		}
		return map[string]any{"direct_ip": map[string]any{"declared_destinations": list}}
	}
	base := directIPLeaseFor(t, map[string]any{
		"command":            ".venv/bin/python3 rate_service.py",
		"capability_request": capReq(declared),
	}, declared)
	if !base.Complete() {
		t.Fatal("base lease is incomplete")
	}

	captured := directIPLeaseFor(t, map[string]any{
		"command": ".venv/bin/python3 rate_service.py",
		"terminal_capture": map[string]any{
			"caption": "Exchange rate cache service demo",
			"winsize": map[string]any{"cols": 120, "rows": 40},
		},
		"capability_request": capReq(declared),
	}, declared)
	if leaseKey(t, captured) != leaseKey(t, base) {
		t.Fatal("a captured-terminal frame minted a second direct-network lease")
	}

	reordered := []string{"https://api.frankfurter.dev:443", "https://open.er-api.com:443"}
	shuffled := directIPLeaseFor(t, map[string]any{
		"command":            ".venv/bin/python3 rate_service.py",
		"capability_request": capReq(reordered),
	}, reordered)
	if leaseKey(t, shuffled) != leaseKey(t, base) {
		t.Fatal("the order the model listed its destinations in minted a second lease")
	}

	widened := directIPLeaseFor(t, map[string]any{
		"command":            ".venv/bin/python3 rate_service.py",
		"capability_request": map[string]any{"direct_ip": true},
	}, nil)
	if leaseKey(t, widened) == leaseKey(t, base) {
		t.Fatal("dropping the declaration rode the narrowed lease")
	}
	other := directIPLeaseFor(t, map[string]any{
		"command":            "rm -f rates.db && .venv/bin/python3 rate_service.py",
		"capability_request": capReq(declared),
	}, declared)
	if leaseKey(t, other) == leaseKey(t, base) {
		t.Fatal("a different command rode the lease")
	}
}

func leaseKey(t *testing.T, lease hitl.DirectIPLease) identitykey.Key {
	t.Helper()
	key, err := lease.IdentityKey()
	if err != nil {
		t.Fatalf("lease identity: %v", err)
	}
	return key
}

func TestDirectIPConfinementDigestIgnoresSocketOverlay(t *testing.T) {
	t.Parallel()
	base := hitl.Contained{
		FSJailed: true,
		Egress:   hitl.ContainedEgressDirectIP,
		Roots:    []string{"/tmp/proj"},
		DirectIP: true,
	}
	plain := directIPConfinementDigest(base)
	withSockets := base
	withSockets.SocketPathsDigest = "sock-a"
	withSockets.SocketCount = 1
	if directIPConfinementDigest(withSockets) != plain {
		t.Fatal("socket overlay changed the direct-IP confinement digest")
	}

	shrunk := base
	shrunk.Roots = []string{"/tmp/other"}
	if directIPConfinementDigest(shrunk) == plain {
		t.Fatal("attached-root change must move the direct-IP confinement digest")
	}
}

func TestDirectIPConfinementDigestKeepsTransportNarrowing(t *testing.T) {
	t.Parallel()
	wide := hitl.Contained{
		FSJailed: true,
		Egress:   hitl.ContainedEgressDirectIP,
		Roots:    []string{"/tmp/proj"},
		DirectIP: true,
		BoundaryPermits: []hitl.BoundaryPermit{{
			Kind: hitl.BoundaryPermitDirectIP, Digest: "enabled", Count: 1,
		}},
	}
	narrow := wide
	narrow.BoundaryPermits = []hitl.BoundaryPermit{{
		Kind: hitl.BoundaryPermitDirectIP, Digest: "udp-123", Count: 1,
	}}
	if directIPConfinementDigest(wide) == directIPConfinementDigest(narrow) {
		t.Fatal("UDP/123 and the open box must not share a confinement digest")
	}
}
