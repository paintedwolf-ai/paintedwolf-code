package approvalstate_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
)

func TestSandboxPathGrantRuntimePendingCoalesce(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	root := "coord-sess"
	proposed, err := approvalstate.WritePathAskKey("/opt/cache")
	if err != nil {
		t.Fatalf("WritePathAskKey: %v", err)
	}

	action, _ := rt.Begin(root, proposed, "tc-a")
	if action != approvalstate.SandboxAskMint {
		t.Fatalf("first Begin: %v", action)
	}
	rt.RegisterPending(root, proposed, "cp-shared")

	action, id := rt.Begin(root, proposed, "tc-b")
	if action != approvalstate.SandboxAskJoin || id != "cp-shared" {
		t.Fatalf("second Begin: action=%v id=%q", action, id)
	}
}

func TestSandboxPathGrantRuntimePerToolCall(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	root := "coord-sess"
	keyA, err := approvalstate.WritePathAskKey("/opt/a")
	if err != nil {
		t.Fatalf("WritePathAskKey a: %v", err)
	}
	keyB, err := approvalstate.WritePathAskKey("/opt/b")
	if err != nil {
		t.Fatalf("WritePathAskKey b: %v", err)
	}

	action, _ := rt.Begin(root, keyA, "same-tc")
	if action != approvalstate.SandboxAskMint {
		t.Fatalf("first: %v", action)
	}
	// One invocation enters the guard once.
	action, _ = rt.Begin(root, keyB, "same-tc")
	if action != approvalstate.SandboxAskSkipToolCall {
		t.Fatalf("same tool_call want SkipToolCall, got %v", action)
	}
}

func TestSandboxWriteRootSessionOverlayKeepsMissingPathAndDedupes(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	root := "coord-sess"
	live := pathgrant.Canonical(t.TempDir())
	missing := pathgrant.Canonical(filepath.Join(t.TempDir(), "not-yet-created"))

	rt.SetPathGrantsSource(func(session, _ string) []pathgrant.Path {
		if session != root {
			return nil
		}
		return []pathgrant.Path{
			{Path: live, Access: pathgrant.AccessWrite, Tree: true},
			{Path: missing, Access: pathgrant.AccessWrite, Tree: true},
			{Path: live, Access: pathgrant.AccessWrite, Tree: false},
			{Path: "/read/only", Access: pathgrant.AccessRead, Tree: true},
		}
	}, pathgrant.AccessWrite)

	got := rt.SessionWriteRoots(root, "")
	if len(got) != 2 || got[0] != live || got[1] != missing {
		t.Fatalf("want deduplicated live+missing write roots, got %v", got)
	}
}
