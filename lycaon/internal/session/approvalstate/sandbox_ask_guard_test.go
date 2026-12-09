package approvalstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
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

func TestApprovedPathGrantsAreNeverTrimmed(t *testing.T) {
	t.Parallel()
	runtime := NewSandboxPathGrantRuntime()
	for i := 0; i < pathRunGrantCap+8; i++ {
		root := "/tmp/root-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if !runtime.GrantChat("root", root, "grant-"+root, "cp-"+root, nil) {
			t.Fatalf("grant %q refused", root)
		}
		runtime.GrantSessionWriteRoot("root", root+"/run")
	}
	if got := len(runtime.ListChatGrants("root")); got != pathRunGrantCap+8 {
		t.Fatalf("held %d approved grants, want all %d", got, pathRunGrantCap+8)
	}
	if got := len(runtime.SessionWriteRoots("root")); got != 2*pathRunGrantCap+8 {
		t.Fatalf("held %d roots, want every approved root plus the %d newest run roots", got, pathRunGrantCap)
	}
}

func TestReleaseRunKeepsApprovedPathGrants(t *testing.T) {
	t.Parallel()
	runtime := NewSandboxPathGrantRuntime()
	runtime.GrantChat("root", "/tmp/approved", "grant-approved", "cp-1", nil)
	runtime.GrantSessionWriteRoot("root", "/tmp/derived")
	runtime.Begin("root", "/tmp/denied", "call-1")
	runtime.Finish("root", "/tmp/denied")

	runtime.ReleaseRun("root")
	roots := runtime.SessionWriteRoots("root")
	if len(roots) != 1 || roots[0] != pathgrant.Canonical("/tmp/approved") {
		t.Fatalf("roots after Stop = %v, want only the approved grant", roots)
	}
	if begin, _ := runtime.Begin("root", "/tmp/denied", "call-2"); begin != SandboxAskMint {
		t.Fatalf("a denial from the stopped run still suppresses the ask: %v", begin)
	}
	runtime.ForgetSession("root")
	if roots := runtime.SessionWriteRoots("root"); len(roots) != 0 {
		t.Fatalf("roots after the chat is disposed = %v", roots)
	}
}

// Two asks that name no chat session are refused before minting and never
// share a grant through a common bucket.
func TestSessionlessAsksNeverShareAGrant(t *testing.T) {
	t.Parallel()
	for _, blank := range []string{"", " ", "\t"} {
		paths := NewSandboxPathGrantRuntime()
		ports := NewSandboxPortGrantRuntime()
		directIP := NewDirectIPCapabilityRuntime()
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

		if paths.GrantChat(blank, "/tmp/first", "grant-a", "cp-a", nil) {
			t.Fatalf("path grant admitted for chat %q", blank)
		}
		paths.GrantSessionWriteRoot(blank, "/tmp/first-run")
		if roots := paths.SessionWriteRoots(blank); len(roots) != 0 {
			t.Fatalf("second sessionless ask sees roots %v", roots)
		}
		if ports.GrantChat(blank, []uint16{8000}, "grant-b", "cp-b", nil) {
			t.Fatalf("port grant admitted for chat %q", blank)
		}
		if grants := ports.ListChatGrants(blank); len(grants) != 0 {
			t.Fatalf("second sessionless ask sees port grants %v", grants)
		}
		lease := testLease("action-a", "req-a", "conf-a")
		if directIP.GrantChat(blank, lease, "grant-c", "cp-c", nil) {
			t.Fatalf("direct IP grant admitted for chat %q", blank)
		}
		if directIP.LeaseCovers(blank, lease) {
			t.Fatalf("second sessionless ask is covered by a direct IP lease")
		}
		if all := paths.ListAllChatGrants(); len(all) != 0 {
			t.Fatalf("sessionless grants stored under %v", all)
		}
	}
}
