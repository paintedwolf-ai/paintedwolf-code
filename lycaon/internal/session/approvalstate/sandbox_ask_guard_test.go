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
	if got := writeRT.SessionExactWriteGrants("root", "proj-1"); len(got) != 1 || got[0].ResolvedPath != grants[3].Path || got[0].Subtree {
		t.Fatalf("exact write grants = %v, want only the file %q", got, grants[3].Path)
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
