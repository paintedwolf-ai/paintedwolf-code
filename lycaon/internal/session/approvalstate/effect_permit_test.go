package approvalstate

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
	"testing"
)

func TestNativeChildOncePermitNeverCoversSiblingOrStructuredCall(t *testing.T) {
	first := hitl.EffectPermitIdentity{SessionID: "session", ToolCallID: "actual-model-call", ExecutionID: "first-child"}
	sibling := first
	sibling.ExecutionID = "second-child"
	legacy := first
	legacy.ExecutionID = ""
	sockets := NewSocketCapabilityRuntime()
	grant := confine.SocketGrant{ApprovedPath: "/fixture/service.sock", ResolvedPath: "/fixture/service.sock", Binding: socketref.Binding{Enforcement: socketref.KernelPathname}}
	sockets.IssuePermit((first).SessionID, first, "same-semantic-action", grant)
	direct := NewDirectIPCapabilityRuntime()
	direct.IssuePermit(first, "same-semantic-action", "request", "confinement")
	for _, other := range []hitl.EffectPermitIdentity{sibling, legacy} {
		if ok, _ := sockets.ConsumePermit(other, "same-semantic-action", grant); ok {
			t.Fatal("socket once permit crossed child identity")
		}
		if direct.Authorized(other, "same-semantic-action") {
			t.Fatal("direct once permit crossed child identity")
		}
	}
	if ok, err := sockets.ConsumePermit(first, "same-semantic-action", grant); err != nil || !ok {
		t.Fatalf("actual socket child lost permit: %v", err)
	}
	if ok, err := direct.ConsumePermit(first, "same-semantic-action", "request", "confinement"); err != nil || !ok {
		t.Fatalf("actual direct child lost permit: %v", err)
	}
	sockets.IssuePermit((legacy).SessionID, legacy, "same-semantic-action", grant)
	direct.IssuePermit(legacy, "same-semantic-action", "request", "confinement")
	if ok, _ := sockets.ConsumePermit(first, "same-semantic-action", grant); ok || direct.Authorized(first, "same-semantic-action") {
		t.Fatal("retained structured authority granted native child")
	}
	if ok, _ := sockets.ConsumePermit(legacy, "same-semantic-action", grant); !ok || !direct.Authorized(legacy, "same-semantic-action") {
		t.Fatal("native correlation broke retained structured authority")
	}
}

// TestOnceGrantPermitBindingProperty verifies that a once grant is consumed by
// exactly one action whose four identifiers match; a second use, a different
// digest, or use after ReleaseRun / ForgetSession is refused.
func TestOnceGrantPermitBindingProperty(t *testing.T) {
	id := hitl.EffectPermitIdentity{SessionID: "sess-1", ToolCallID: "call-1", ExecutionID: "exec-1"}
	const actionDigest = "action-digest-1"
	const reqDigest = "request-digest-1"
	const confDigest = "confinement-digest-1"

	t.Run("direct_ip_single_consumption_and_digest_binding", func(t *testing.T) {
		rt := NewDirectIPCapabilityRuntime()
		rt.IssuePermit(id, actionDigest, reqDigest, confDigest)

		// Wrong identity fields must never consume or match.
		wrongIdentities := []hitl.EffectPermitIdentity{
			{SessionID: "sess-other", ToolCallID: id.ToolCallID, ExecutionID: id.ExecutionID},
			{SessionID: id.SessionID, ToolCallID: "call-other", ExecutionID: id.ExecutionID},
			{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: "exec-other"},
			{SessionID: id.SessionID, ToolCallID: id.ToolCallID, ExecutionID: ""},
		}
		for _, badID := range wrongIdentities {
			if ok, _ := rt.ConsumePermit(badID, actionDigest, reqDigest, confDigest); ok {
				t.Fatalf("consumed permit with mismatched identity %+v", badID)
			}
		}
		// Wrong action digest must not consume.
		if ok, _ := rt.ConsumePermit(id, "action-other", reqDigest, confDigest); ok {
			t.Fatal("consumed permit with mismatched action digest")
		}
		// Exact 4 identifiers succeed once.
		if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); err != nil || !ok {
			t.Fatalf("exact permit failed: ok=%v err=%v", ok, err)
		}
		// Second use is refused.
		if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); err != nil || ok {
			t.Fatalf("second consumption succeeded: ok=%v err=%v", ok, err)
		}

		// Mismatched request digest is refused and burns the permit.
		rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
		if ok, err := rt.ConsumePermit(id, actionDigest, "request-other", confDigest); err == nil || ok {
			t.Fatalf("mismatched request digest allowed: ok=%v err=%v", ok, err)
		}
		if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
			t.Fatal("permit survived mismatched request digest attempt")
		}

		// Mismatched confinement digest is refused and burns the permit.
		rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
		if ok, err := rt.ConsumePermit(id, actionDigest, reqDigest, "confinement-other"); err == nil || ok {
			t.Fatalf("mismatched confinement digest allowed: ok=%v err=%v", ok, err)
		}
	})

	t.Run("direct_ip_refused_after_release_run_and_forget_session", func(t *testing.T) {
		rt := NewDirectIPCapabilityRuntime()
		rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
		rt.ReleaseRun(id.SessionID)
		if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
			t.Fatal("permit survived ReleaseRun")
		}

		rt.IssuePermit(id, actionDigest, reqDigest, confDigest)
		rt.ForgetSession(id.SessionID)
		if ok, _ := rt.ConsumePermit(id, actionDigest, reqDigest, confDigest); ok {
			t.Fatal("permit survived ForgetSession")
		}
	})

	t.Run("socket_single_consumption_and_release", func(t *testing.T) {
		rt := NewSocketCapabilityRuntime()
		g := confine.SocketGrant{
			ApprovedPath: "/fixture/svc.sock",
			ResolvedPath: "/fixture/svc.sock",
			Binding:      socketref.Binding{Enforcement: socketref.KernelPathname},
		}
		rt.IssuePermit("root-1", id, actionDigest, g)

		// Wrong action digest or different target is refused.
		if ok, _ := rt.ConsumePermit(id, "action-other", g); ok {
			t.Fatal("socket permit matched wrong action digest")
		}
		otherTarget := g
		otherTarget.ApprovedPath = "/fixture/other.sock"
		otherTarget.ResolvedPath = "/fixture/other.sock"
		if ok, _ := rt.ConsumePermit(id, actionDigest, otherTarget); ok {
			t.Fatal("socket permit matched different socket target")
		}

		// Exact match succeeds once, second use fails.
		if ok, err := rt.ConsumePermit(id, actionDigest, g); err != nil || !ok {
			t.Fatalf("exact socket permit failed: ok=%v err=%v", ok, err)
		}
		if ok, err := rt.ConsumePermit(id, actionDigest, g); err != nil || ok {
			t.Fatalf("second socket consumption succeeded: ok=%v err=%v", ok, err)
		}

		// Refused after ReleaseRun and ForgetSession.
		rt.IssuePermit("root-1", id, actionDigest, g)
		rt.ReleaseRun("root-1")
		if ok, _ := rt.ConsumePermit(id, actionDigest, g); ok {
			t.Fatal("socket permit survived ReleaseRun")
		}
		rt.IssuePermit("root-1", id, actionDigest, g)
		rt.ForgetSession("root-1")
		if ok, _ := rt.ConsumePermit(id, actionDigest, g); ok {
			t.Fatal("socket permit survived ForgetSession")
		}
	})
}
