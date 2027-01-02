package approvalstate

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
)

func mustAskKey(t *testing.T, fn func(string) (AskKey, error), raw string) AskKey {
	t.Helper()
	key, err := fn(raw)
	if err != nil {
		t.Fatalf("construct ask key %q: %v", raw, err)
	}
	return key
}

// Matching calls join an open card; settled cards release the reservation.
func TestAskGuardCoalescesAcrossBothRuntimes(t *testing.T) {
	t.Parallel()
	writeKey := mustAskKey(t, WritePathAskKey, "/tmp/root")
	portKey := mustAskKey(t, PortAskKey, "3000")
	for _, tc := range []struct {
		name string
		gate func() AskGate
		key  AskKey
	}{
		{"path grants", func() AskGate { return NewSandboxPathGrantRuntime() }, writeKey},
		{"listen leases", func() AskGate { return NewSandboxPortGrantRuntime() }, portKey},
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

			gate.FinishCheckpoint("root", tc.key, "cp-1")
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
	writeKey := mustAskKey(t, WritePathAskKey, "/tmp/root")
	portKey := mustAskKey(t, PortAskKey, "any")

	paths.Begin("root", writeKey, "call-1")
	paths.RegisterPending("root", writeKey, "cp-1")
	paths.FinishCheckpoint("root", writeKey, "cp-1")

	if begin, _ := listens.Begin("root", portKey, "call-2"); begin != SandboxAskMint {
		t.Fatalf("listen ask after a write-root denial = %v, want mint", begin)
	}
}

func TestAskKeyRejectsInvalidAndSeparatesKinds(t *testing.T) {
	t.Parallel()
	for name, ctor := range map[string]func(string) (AskKey, error){
		"write":        WritePathAskKey,
		"create-dir":   CreateDirectoryAskKey,
		"read":         ReadPathAskKey,
		"controlplane": ControlPlaneAskKey,
		"port":         PortAskKey,
	} {
		if _, err := ctor(""); !errors.Is(err, ErrInvalidAskKey) {
			t.Fatalf("%s empty subject err = %v, want ErrInvalidAskKey", name, err)
		}
		if _, err := ctor("   "); !errors.Is(err, ErrInvalidAskKey) {
			t.Fatalf("%s blank subject err = %v, want ErrInvalidAskKey", name, err)
		}
	}

	rt := NewSandboxPathGrantRuntime()
	invalid := AskKey{Kind: AskKindWritePath, Subject: ""}
	if _, err := rt.LockPublish("root", invalid); !errors.Is(err, ErrInvalidAskKey) {
		t.Fatalf("LockPublish invalid key err = %v, want ErrInvalidAskKey", err)
	}
	if begin, _ := rt.Begin("root", invalid, "call-1"); begin != SandboxAskInvalidKey {
		t.Fatalf("Begin invalid key = %v, want SandboxAskInvalidKey", begin)
	}

	writeKey := mustAskKey(t, WritePathAskKey, "/tmp/dir-test")
	createKey := mustAskKey(t, CreateDirectoryAskKey, "/tmp/dir-test")
	rt.RegisterPending("root", createKey, "cp-create")
	if begin, existing := rt.Begin("root", createKey, "call-c"); begin != SandboxAskJoin || existing != "cp-create" {
		t.Fatalf("create-dir join = %v/%q, want join cp-create", begin, existing)
	}
	if begin, _ := rt.Begin("root", writeKey, "call-w"); begin != SandboxAskMint {
		t.Fatalf("plain write beside pending create-dir = %v, want mint", begin)
	}

	cpKey := mustAskKey(t, ControlPlaneAskKey, "digest-1")
	if cpKey.SharesCard() {
		t.Fatal("control-plane key reported SharesCard() = true, want false")
	}
	rt.RegisterPending("root", cpKey, "cp-control")
	if begin, existing := rt.Begin("root", cpKey, "call-cp2"); begin != SandboxAskMint || existing != "" {
		t.Fatalf("control-plane concurrent ask = %v/%q, want mint (no card sharing)", begin, existing)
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
	key := mustAskKey(t, WritePathAskKey, "/tmp/denied")
	runtime.Begin("root", key, "call-1")
	runtime.RegisterPending("root", key, "cp-1")
	runtime.FinishCheckpoint("root", key, "cp-1")

	runtime.ReleaseRun("root")
	if begin, _ := runtime.Begin("root", key, "call-2"); begin != SandboxAskMint {
		t.Fatalf("a denial from the stopped run still suppresses the ask: %v", begin)
	}
	runtime.ForgetSession("root")
}

// Two asks that name no chat session are refused before minting and never
// share a grant through a common bucket.
func TestSessionlessAsksNeverShareAGrant(t *testing.T) {
	t.Parallel()
	writeKey := mustAskKey(t, WritePathAskKey, "/tmp/root")
	for _, blank := range []string{"", " ", "\t"} {
		paths := NewSandboxPathGrantRuntime()
		ports := NewSandboxPortGrantRuntime()
		store := settings.NewMemoryCapabilityGrantStore()
		directIP := NewDirectIPCapabilityRuntime(store)
		for _, gate := range []AskGate{paths, ports} {
			for _, call := range []string{"call-1", "call-2"} {
				if begin, existing := gate.Begin(blank, writeKey, call); begin != SandboxAskNoChat || existing != "" {
					t.Fatalf("Begin(%q, %s) = %v/%q, want no-chat refusal", blank, call, begin, existing)
				}
			}
			gate.RegisterPending(blank, writeKey, "cp-1")
			if begin, _ := gate.Begin(blank, writeKey, "call-3"); begin != SandboxAskNoChat {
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
	rt := NewSandboxPathGrantRuntime()
	key := mustAskKey(t, WritePathAskKey, "/tmp/overlap-root")
	if done := rt.ActiveAskDone("sess-1", key); done != nil {
		t.Fatalf("ActiveAskDone before EnterAsk = %v, want nil", done)
	}
	leave1 := rt.EnterAsk("sess-1", key)
	leave2 := rt.EnterAsk("sess-1", key)
	done := rt.ActiveAskDone("sess-1", key)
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
	if after := rt.ActiveAskDone("sess-1", key); after != nil {
		t.Fatalf("ActiveAskDone after release = %v, want nil", after)
	}

	_ = rt.EnterAsk("sess-2", key)
	forgotten := rt.ActiveAskDone("sess-2", key)
	if forgotten == nil {
		t.Fatal("ActiveAskDone for sess-2 = nil")
	}
	rt.ForgetSession("sess-2")
	select {
	case <-forgotten:
	default:
		t.Fatal("ForgetSession did not close active ask end channel")
	}
}
