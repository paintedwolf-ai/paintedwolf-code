package approvalstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
)

// Matching calls join an open card; settled cards release the reservation.
func TestAskGuardCoalescesAcrossBothRuntimes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		gate func() AskGate
		key  string
	}{
		{"path grants", func() AskGate { return NewSandboxPathGrantRuntime() }, "/tmp/root"},
		{"listen leases", func() AskGate { return NewSandboxPortGrantRuntime() }, "3000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gate := tc.gate()

			if begin, _ := gate.Begin("root", tc.key, "call-1"); begin != SandboxAskMint {
				t.Fatalf("first ask = %v, want mint", begin)
			}
			if begin, _ := gate.Begin("root", tc.key, "call-1"); begin != SandboxAskSkipToolCall {
				t.Fatalf("same tool call = %v, want skip", begin)
			}

			gate.RegisterPending("root", tc.key, "cp-1")
			begin, existing := gate.Begin("root", tc.key, "call-2")
			if begin != SandboxAskJoin || existing != "cp-1" {
				t.Fatalf("concurrent ask = %v/%q, want join on cp-1", begin, existing)
			}

			gate.Finish("root", tc.key)
			if begin, _ := gate.Begin("root", tc.key, "call-3"); begin != SandboxAskMint {
				t.Fatalf("after settlement = %v, want mint", begin)
			}
		})
	}
}

func TestAskGuardKeepsCapabilitiesApart(t *testing.T) {
	t.Parallel()
	// One guard per capability: denying a write root leaves a listener ask open.
	paths := NewSandboxPathGrantRuntime()
	listens := NewSandboxPortGrantRuntime()

	paths.Begin("root", "/tmp/root", "call-1")
	paths.Finish("root", "/tmp/root")

	if begin, _ := listens.Begin("root", "any", "call-2"); begin != SandboxAskMint {
		t.Fatalf("listen ask after a write-root denial = %v, want mint", begin)
	}
}

func TestPathRuntimeReadsWriteAndReadGrantsFromGateSource(t *testing.T) {
	t.Parallel()
	grants := []pathgrant.Path{
		{Path: pathgrant.Canonical("/tmp/write-dir"), Access: pathgrant.AccessWrite, Tree: true},
		{Path: pathgrant.Canonical("/tmp/read-dir"), Access: pathgrant.AccessRead, Tree: true},
		{Path: pathgrant.Canonical("/tmp/read-file"), Access: pathgrant.AccessRead, Tree: false},
		{Path: pathgrant.Canonical("/tmp/exact-write-file"), Access: pathgrant.AccessWrite, Tree: false},
	}
	source := func(session, project string) []pathgrant.Path {
		if session == "root" && project == "proj-1" {
			return grants
		}
		return nil
	}
	writeRT := NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(source, pathgrant.AccessWrite)
	readRT := NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(source, pathgrant.AccessRead)

	if got := writeRT.SessionWriteRoots("root", "proj-1"); len(got) != 1 || got[0] != grants[0].Path {
		t.Fatalf("write roots = %v, want [%s]", got, grants[0].Path)
	}
	if got := readRT.SessionWriteRoots("root", "proj-1"); len(got) != 2 {
		t.Fatalf("read roots = %v, want both folder and file read grants", got)
	}
	if got := writeRT.SessionWriteRoots("root", "proj-other"); len(got) != 0 {
		t.Fatalf("other project write roots = %v, want empty", got)
	}
}

func TestReleaseRunClearsPendingReviews(t *testing.T) {
	t.Parallel()
	runtime := NewSandboxPathGrantRuntime()
	runtime.Begin("root", "/tmp/denied", "call-1")
	runtime.Finish("root", "/tmp/denied")

	runtime.ReleaseRun("root")
	if begin, _ := runtime.Begin("root", "/tmp/denied", "call-2"); begin != SandboxAskMint {
		t.Fatalf("a denial from the stopped run still suppresses the ask: %v", begin)
	}
	runtime.ForgetSession("root")
}

// Two asks that name no chat session are refused before minting and never
// share a grant through a common bucket.
func TestSessionlessAsksNeverShareAGrant(t *testing.T) {
	t.Parallel()
	for _, blank := range []string{"", " ", "\t"} {
		paths := NewSandboxPathGrantRuntime()
		ports := NewSandboxPortGrantRuntime()
		store := settings.NewMemoryCapabilityGrantStore()
		directIP := NewDirectIPCapabilityRuntime(store)
		for _, gate := range []AskGate{paths, ports} {
			for _, call := range []string{"call-1", "call-2"} {
				if begin, existing := gate.Begin(blank, "/tmp/root", call); begin != SandboxAskNoChat || existing != "" {
					t.Fatalf("Begin(%q, %s) = %v/%q, want no-chat refusal", blank, call, begin, existing)
				}
			}
			gate.RegisterPending(blank, "/tmp/root", "cp-1")
			if begin, _ := gate.Begin(blank, "/tmp/root", "call-3"); begin != SandboxAskNoChat {
				t.Fatalf("Begin(%q) after a sessionless pending = %v, want no-chat refusal", blank, begin)
			}
		}

		if roots := paths.SessionWriteRoots(blank, "proj-1"); len(roots) != 0 {
			t.Fatalf("sessionless ask sees write roots %v", roots)
		}
		if granted, listed := ports.SessionPortsForProject(blank, "proj-1"); granted || len(listed) != 0 {
			t.Fatalf("sessionless ask sees port grants granted=%v ports=%v", granted, listed)
		}
		lease := testLease("action-a", "req-a", "conf-a")
		if applyDirectIPChatGrant(store, blank, lease, "grant-c", "cp-c", nil) {
			t.Fatalf("direct IP grant admitted for chat %q", blank)
		}
		if directIP.LeaseCovers(blank, lease) {
			t.Fatalf("second sessionless ask is covered by a direct IP lease")
		}
		id := hitl.EffectPermitIdentity{SessionID: blank, ToolCallID: "tc-1"}
		directIP.IssuePermit(id, "action-a", "req-a", "conf-a")
		if directIP.Authorized(id, "action-a") {
			t.Fatalf("sessionless direct IP permit was authorized for chat %q", blank)
		}
	}
}

func TestEnterAskClosesWaitableEndWhenLastCallerLeavesOrSessionForgotten(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		make   func() (AskGate, func(string))
		rawKey string
	}{
		{"path runtime", func() (AskGate, func(string)) {
			rt := NewSandboxPathGrantRuntime()
			return rt, rt.ForgetSession
		}, "/tmp/overlap-root"},
		{"port runtime", func() (AskGate, func(string)) {
			rt := NewSandboxPortGrantRuntime()
			return rt, rt.ForgetSession
		}, "3000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gate, forget := tc.make()
			if done := gate.ActiveAskDone("sess-1", tc.rawKey); done != nil {
				t.Fatalf("ActiveAskDone before EnterAsk = %v, want nil", done)
			}
			leave1 := gate.EnterAsk("sess-1", tc.rawKey)
			leave2 := gate.EnterAsk("sess-1", tc.rawKey)
			done := gate.ActiveAskDone("sess-1", tc.rawKey)
			if done == nil {
				t.Fatal("ActiveAskDone during active ask = nil")
			}
			leave1()
			select {
			case <-done:
				t.Fatal("ActiveAskDone closed while a second caller still held the ask")
			default:
			}
			leave2()
			select {
			case <-done:
			default:
				t.Fatal("ActiveAskDone did not close after the last caller left")
			}
			if after := gate.ActiveAskDone("sess-1", tc.rawKey); after != nil {
				t.Fatalf("ActiveAskDone after release = %v, want nil", after)
			}

			_ = gate.EnterAsk("sess-2", tc.rawKey)
			forgotten := gate.ActiveAskDone("sess-2", tc.rawKey)
			if forgotten == nil {
				t.Fatal("ActiveAskDone for sess-2 = nil")
			}
			forget("sess-2")
			select {
			case <-forgotten:
			default:
				t.Fatal("ForgetSession did not close active ask end channel")
			}
		})
	}
}
